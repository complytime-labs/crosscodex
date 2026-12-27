-- Initial schema for CrossCodex: the baseline every database starts from.
--
-- Migrations run as the schema owner (`crosscodexd migrate`). The daemon and
-- every service connect as the restricted roles created below, never as the
-- owner: row-level security is enabled but not forced, so the owner and
-- superusers bypass it, and tenant isolation would otherwise rest on
-- application code alone. pkg/db/doc.go describes the role model.
--
-- Refusal triggers (refuse_change and the immutability triggers) fire for
-- every role, including the owner and superusers. Only a role able to disable
-- them can bypass them: the table owner (ALTER TABLE ... DISABLE TRIGGER) or a
-- superuser (that, or session_replication_role = replica). This relies on no
-- application role owning these tables or being superuser.
--
-- Error messages raised here are actionable: they say what happened, why it
-- was blocked, and what to do instead.

-- ============================================================================
-- Roles
-- ============================================================================
-- Roles are cluster-wide and survive a dropped database, so each is created
-- only if missing. Passwords are set by the operator
-- (ALTER ROLE ... PASSWORD ...), never by a migration.

-- app_user serves network requests and owns nothing. RLS policies are not
-- enforced for the table owner, so application connections use this role
-- and PostgreSQL, not application code, enforces tenant isolation.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'app_user') THEN
        CREATE ROLE app_user LOGIN;
    END IF;
END
$$;

-- graph_user runs graph operations. AGE cypher commands internally perform
-- DDL (creating label tables, altering sequences) inside per-tenant graph
-- schemas, and PostgreSQL requires the calling role to OWN those objects for
-- DDL. A dedicated role keeps the blast radius contained: it owns graph
-- schemas but has zero access to relational tables, and vice versa for
-- app_user.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'graph_user') THEN
        CREATE ROLE graph_user LOGIN;
    END IF;
END
$$;

-- retention_purge is a NOLOGIN group role whose membership authorises the
-- delete-path carve-out in the immutability triggers (pg_has_role check).
-- Role membership is engine-enforced and cannot be self-granted; app_user is
-- NOT a member.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'retention_purge') THEN
        CREATE ROLE retention_purge NOLOGIN;
    END IF;
END
$$;

-- purge_user is the LOGIN role of the retention-purge service. It holds only
-- the SELECT and DELETE grants the purge needs (see "Retention") and does
-- NOT inherit app_user's broader INSERT/UPDATE grants.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'purge_user') THEN
        CREATE ROLE purge_user LOGIN;
    END IF;
END
$$;

GRANT retention_purge TO purge_user;

-- backup_user runs `crosscodexd admin backup`. It needs REPLICATION so
-- WAL-G can stream BASE_BACKUP, pg_read_all_settings because WAL-G reads
-- data_directory (a superuser-only setting) before every backup, and it
-- must enumerate tenant IDs so the objects step can open each tenant's
-- object store (see "Tenants"). It gets nothing else: no tenant data, no
-- writes, no RLS bypass.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'backup_user') THEN
        CREATE ROLE backup_user LOGIN REPLICATION;
    END IF;
END
$$;

-- Read-only: lets the role see settings, not change them.
GRANT pg_read_all_settings TO backup_user;

-- tenant_admin runs `crosscodexd admin tenant`, `admin reviewer`,
-- `admin identity` and `admin retention scan --all-tenants`, so operators
-- can manage tenants and reviewers without the owner or superuser
-- credential. It holds no table, sequence or schema
-- grant: it may only EXECUTE the SECURITY DEFINER functions in "Tenant
-- administration". It cannot read tenant data or bulk-UPDATE, DELETE or
-- TRUNCATE tenants.
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'tenant_admin') THEN
        CREATE ROLE tenant_admin LOGIN;
    END IF;
END
$$;

-- ============================================================================
-- Refusal trigger
-- ============================================================================
-- refuse_change raises its trigger argument as an insufficient_privilege
-- error. The permanent tables below attach it to DELETE, UPDATE and TRUNCATE
-- with a message naming the supported alternative.

CREATE FUNCTION public.refuse_change() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = TG_ARGV[0];
END
$$;
REVOKE ALL ON FUNCTION public.refuse_change() FROM PUBLIC;

-- ============================================================================
-- Tenants and identity
-- ============================================================================
-- Judgements are never deleted; tenants and reviewers are soft-deleted, can
-- be hidden behind a pseudonym an admin can trace, and every identity change
-- is recorded in identity_events with a signed in-toto link
-- (docs/dev/design-principles.md "Identity lifecycle").
--
-- app_user and graph_user serve network requests, so a compromised or buggy
-- service must not be able to erase or rewrite who decided what. app_user
-- has no DELETE or UPDATE on tenants (no app code needs them; UPDATE would
-- let a tenant-scoped session un-delete its own tenant) and only SELECT on
-- reviewers. identity_events has no grant to any role.

-- Tenant lifecycle. pkg/db TenantStatus* mirror the status list. A deleted
-- tenant keeps its row and data; it may additionally be hidden, after which
-- list_tenants shows only its pseudonym. The pseudonym is kept on unhide and
-- restore so hiding again yields the same one and old reports stay
-- traceable.
CREATE TABLE IF NOT EXISTS tenants (
    tenant_id    TEXT PRIMARY KEY,
    display_name TEXT NOT NULL,
    status       TEXT NOT NULL DEFAULT 'active',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at   timestamptz,
    deleted_by   text,
    pseudonym    text UNIQUE,
    hidden_at    timestamptz,
    CONSTRAINT tenants_status_check CHECK (status IN ('active', 'suspended', 'deleted')),
    CONSTRAINT tenants_deleted_consistent
        CHECK ((status = 'deleted') = (deleted_at IS NOT NULL AND deleted_by IS NOT NULL)),
    CONSTRAINT tenants_hidden_consistent
        CHECK (hidden_at IS NULL OR (status = 'deleted' AND pseudonym IS NOT NULL)),
    CONSTRAINT tenants_pseudonym_format
        CHECK (pseudonym IS NULL OR pseudonym ~ '^hidden-tenant-[0-9a-f]{16}$'),
    -- Tenant IDs starting with 'hidden-' are reserved for pseudonyms of
    -- hidden tenants. A constraint, not only provision_tenant's check,
    -- because EnsureTenant inserts tenants directly.
    CONSTRAINT tenants_id_not_reserved CHECK (tenant_id NOT LIKE 'hidden-%')
);

ALTER TABLE tenants ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON tenants
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT ON tenants TO app_user;

-- Column-level grant: tenant_id only, so display_name and status stay hidden
-- from backup_user.
GRANT SELECT (tenant_id) ON public.tenants TO backup_user;

-- tenant_isolation matches zero rows without app.current_tenant, and
-- backup_user must see every tenant, so it gets its own SELECT-only policy.
-- A policy filters rows; the grant above is what permits the read at all.
CREATE POLICY backup_list_tenants ON public.tenants
    FOR SELECT TO backup_user
    USING (true);

CREATE TRIGGER tenants_refuse_delete
    BEFORE DELETE ON public.tenants
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'tenants are never hard-deleted because their judgements are permanent. Run ''crosscodexd admin tenant delete --tenant <id> --by <operator> --reason <text>'' to soft-delete instead.');
CREATE TRIGGER tenants_refuse_truncate
    BEFORE TRUNCATE ON public.tenants
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'tenants are never hard-deleted because their judgements are permanent, so TRUNCATE is refused. Run ''crosscodexd admin tenant delete --tenant <id> --by <operator> --reason <text>'' to soft-delete each tenant instead.');

-- identity_events is the append-only audit log of identity changes and
-- traces. request holds the canonical request JSON; attestation is a signed
-- in-toto link whose single material digest is sha256(request), so a
-- verifier needs only the row and the public key. No role is granted any
-- privilege on it: rows are written only by the SECURITY DEFINER functions
-- in "Tenant administration", and tenant_admin reads them only through
-- export_identity_events.
CREATE TABLE public.identity_events (
    event_id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    occurred_at        timestamptz NOT NULL DEFAULT now(),
    action             text NOT NULL CHECK (action IN ('add', 'delete', 'restore', 'hide', 'unhide', 'trace')),
    kind               text NOT NULL CHECK (kind IN ('tenant', 'reviewer')),
    tenant_id          text NOT NULL REFERENCES public.tenants (tenant_id) ON DELETE RESTRICT,
    identity_id        text NOT NULL,
    actor              text NOT NULL,
    db_user            text NOT NULL DEFAULT session_user,
    reason             text NOT NULL,
    request            bytea NOT NULL,
    attestation        bytea NOT NULL,
    attestation_sha256 text GENERATED ALWAYS AS (encode(sha256(attestation), 'hex')) STORED
);
REVOKE ALL ON public.identity_events FROM PUBLIC;
CREATE TRIGGER identity_events_refuse_update
    BEFORE UPDATE OR DELETE ON public.identity_events
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'identity_events is an append-only audit log; rows are never changed or removed.');
CREATE TRIGGER identity_events_refuse_truncate
    BEFORE TRUNCATE ON public.identity_events
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'identity_events is an append-only audit log; rows are never changed or removed.');

-- reviewers registers, per tenant, the people who record human verdicts:
-- determined_by on a human verdict holds reviewer_id. Rows are soft-deleted
-- and hidden like tenants. app_user reads it to show a hidden reviewer's
-- pseudonym; every change goes through the tenant_admin functions.
-- reviewers_id_format mirrors db.ValidateReviewerID (MaxReviewerBytes
-- = 256); Go stays the boundary check that also refuses format characters.
CREATE TABLE public.reviewers (
    tenant_id   text NOT NULL REFERENCES public.tenants (tenant_id) ON DELETE RESTRICT,
    reviewer_id text NOT NULL,
    status      text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'deleted')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  text NOT NULL,
    deleted_at  timestamptz,
    deleted_by  text,
    pseudonym   text UNIQUE,
    hidden_at   timestamptz,
    PRIMARY KEY (tenant_id, reviewer_id),
    CONSTRAINT reviewers_id_format
        CHECK (reviewer_id !~ '^\s*$' AND octet_length(reviewer_id) <= 256
               AND reviewer_id !~ '[\u0001-\u001F\u007F-\u009F]' AND reviewer_id = btrim(reviewer_id)),
    -- IDs starting with 'hidden-' are reserved, so output can never show a
    -- real reviewer ID that looks like a pseudonym.
    CONSTRAINT reviewers_id_not_reserved CHECK (reviewer_id NOT LIKE 'hidden-%'),
    CONSTRAINT reviewers_pseudonym_format
        CHECK (pseudonym IS NULL OR pseudonym ~ '^hidden-reviewer-[0-9a-f]{16}$'),
    CONSTRAINT reviewers_deleted_consistent
        CHECK ((status = 'deleted') = (deleted_at IS NOT NULL AND deleted_by IS NOT NULL)),
    CONSTRAINT reviewers_hidden_consistent
        CHECK (hidden_at IS NULL OR (status = 'deleted' AND pseudonym IS NOT NULL))
);
ALTER TABLE public.reviewers ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON public.reviewers
    USING (tenant_id = current_setting('app.current_tenant', true));
GRANT SELECT ON public.reviewers TO app_user;
CREATE TRIGGER reviewers_refuse_delete
    BEFORE DELETE ON public.reviewers
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'reviewers are never deleted because their judgements are permanent. Run ''crosscodexd admin reviewer delete'' to soft-delete instead.');
CREATE TRIGGER reviewers_refuse_truncate
    BEFORE TRUNCATE ON public.reviewers
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'reviewers are never deleted because their judgements are permanent, so TRUNCATE is refused. Run ''crosscodexd admin reviewer delete'' to soft-delete each reviewer instead.');

-- ============================================================================
-- Jobs and pipeline results
-- ============================================================================

CREATE TABLE IF NOT EXISTS jobs (
    job_id        TEXT PRIMARY KEY,
    tenant_id     TEXT NOT NULL REFERENCES tenants(tenant_id),
    status        TEXT NOT NULL DEFAULT 'pending',
    config        JSONB,
    created_by    TEXT NOT NULL,
    error_message TEXT NOT NULL DEFAULT '',
    -- Classifies error_message's cause (pipeline.ClassifyJobError), so a
    -- retry that cannot succeed is refused without matching the text.
    -- A retry may fix: '' (no failure, or an unclassified one),
    -- result_cache_unavailable, llm_unavailable and llm_output_truncated.
    -- Refused: attestation_invalid,
    -- analyzers_changed, missing_catalog, empty_target_catalog and
    -- result_cache_corrupt (both retry forms, except a new job from a job
    -- already started with --no-cache, which is the remedy itself).
    error_class   TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Target of the composite foreign keys of the result-cache tables:
    -- foreign-key checks ignore RLS, so a single-column key would let a row
    -- of one tenant name another tenant's job (as for catalogs).
    CONSTRAINT jobs_job_tenant_key UNIQUE (job_id, tenant_id)
);

ALTER TABLE jobs ENABLE ROW LEVEL SECURITY;

-- Jobs: combined tenant + optional user ownership policy.
-- When app.current_user is set, both must match.
-- When app.current_user is not set (NULL or empty), only tenant isolation applies.
-- COALESCE is required because current_setting(..., true) returns NULL (not
-- empty string) when the variable has never been set in the session.
CREATE POLICY tenant_isolation ON jobs
    USING (
        tenant_id = current_setting('app.current_tenant', true)
        AND (
            created_by = current_setting('app.current_user', true)
            OR COALESCE(current_setting('app.current_user', true), '') = ''
        )
    )
    WITH CHECK (
        tenant_id = current_setting('app.current_tenant', true)
        AND (
            created_by = current_setting('app.current_user', true)
            OR COALESCE(current_setting('app.current_user', true), '') = ''
        )
    );

GRANT SELECT, INSERT, UPDATE, DELETE ON jobs TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS job_stages (
    job_id        TEXT NOT NULL REFERENCES jobs(job_id),
    stage_name    TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'pending',
    started_at    TIMESTAMPTZ,
    completed_at  TIMESTAMPTZ,
    tenant_id     TEXT NOT NULL REFERENCES tenants(tenant_id),
    retry_count   INTEGER NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    -- cache_attempt names the result-cache attempt (#243) whose signed
    -- checkpoint sealed an analyzer stage's completion, set in the same
    -- transaction that marks the stage completed; NULL when no attempt was
    -- sealed (cache disabled or off) and after a reset. It is a pointer, not
    -- evidence: readers verify the checkpoint it names. Someone who can
    -- write this table can repoint it only to another genuine signed attempt
    -- of the same job and analyzer.
    cache_attempt TEXT,
    -- panel_record is the JSON the panel diversity check (#260) wrote for a
    -- panel analyzer stage: the upstream model each alias reported and
    -- whether allow_shared_panel_models was in effect. NULL until the check
    -- runs and for stages that predate it; it survives a resume and is
    -- cleared with the rest of the stage on a reset.
    panel_record TEXT,
    -- stage_record is the JSON (pkg/cleaning.StageRecord) naming the prompt,
    -- prompt version and per-alias model revisions that produced an analyzer
    -- stage's result, written with its completion, so a later cleaning pass
    -- can tell a verdict from a stale prompt or model. NULL for a stage that
    -- rendered no prompt and for stages that predate it, which are unknown,
    -- never stale; cleared with the rest of the stage on a reset.
    stage_record TEXT,
    PRIMARY KEY (job_id, stage_name)
);

ALTER TABLE job_stages ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON job_stages
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON job_stages TO app_user;

-- ---------------------------------------------------------------------------

-- Per-stage task progress for `run status` (issue #278).
-- One row per (job, stage) counts the stage's tasks as they finish, so an
-- operator can see done/total, failures, retries and cache hits while the job
-- runs. A stage that has not announced its size holds
-- tasks_total 0 until it does.
--
-- app_user is a restricted role so that a compromised daemon cannot truncate,
-- alter or bypass tenant isolation on this table: it may only read and write
-- rows of the tenant named by app.current_tenant. Unlike job_stages there is
-- no completed-job immutability trigger: progress is a live counter, and a
-- finished job's final counts are archived by retention.
CREATE TABLE IF NOT EXISTS job_stage_progress (
    tenant_id        TEXT NOT NULL REFERENCES tenants(tenant_id),
    job_id           TEXT NOT NULL,
    stage_name       TEXT NOT NULL,
    tasks_total      INTEGER NOT NULL DEFAULT 0 CHECK (tasks_total >= 0),
    tasks_done       INTEGER NOT NULL DEFAULT 0 CHECK (tasks_done >= 0),
    tasks_succeeded  INTEGER NOT NULL DEFAULT 0 CHECK (tasks_succeeded >= 0),
    tasks_failed     INTEGER NOT NULL DEFAULT 0 CHECK (tasks_failed >= 0),
    tasks_retried    INTEGER NOT NULL DEFAULT 0 CHECK (tasks_retried >= 0),
    tasks_cache_hits INTEGER NOT NULL DEFAULT 0 CHECK (tasks_cache_hits >= 0),
    last_success_at  TIMESTAMPTZ,
    -- When a running stage was last seen waiting: a progress flush interval in
    -- which the workers finished only tasks that were not its own, so
    -- `run status` can say a stage is waiting for its turn on the shared
    -- workers. A timestamp only: the row names no other job or tenant.
    last_waiting_at  TIMESTAMPTZ,
    -- Why tasks_failed failed: a JSON array of {"reason", "model", "count"}
    -- objects, one per (reason, model), counts summing to tasks_failed.
    -- reason is a member of the closed set analysis.FailureReason; model is
    -- the alias the task was sent to ("" for the default model). The upsert
    -- merges it per (reason, model) like the counters; the store checks the
    -- elements and the sum when it reads, since a CHECK cannot look inside
    -- the array.
    failures         JSONB NOT NULL DEFAULT '[]'::jsonb,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, job_id, stage_name),
    CONSTRAINT job_stage_progress_done_check CHECK (tasks_done = tasks_succeeded + tasks_failed),
    CONSTRAINT job_stage_progress_failures_check CHECK (jsonb_typeof(failures) = 'array'),
    -- Composite so the check names the row's own tenant: foreign key checks
    -- bypass RLS, so a job_id alone would let one tenant attach a row to
    -- another tenant's job.
    CONSTRAINT job_stage_progress_job_tenant_fkey
        FOREIGN KEY (job_id, tenant_id) REFERENCES public.jobs (job_id, tenant_id)
);

ALTER TABLE job_stage_progress ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON job_stage_progress
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON job_stage_progress TO app_user;

-- ---------------------------------------------------------------------------

-- vote_summaries holds one row per analyzer contribution to a (source, target)
-- pair, not one row per pair. analyzer_name names the analyzer that produced
-- the row, as in analysis_results.analyzer_name ('requires' or 'relationship'
-- today); a pair both analyzers report has two rows. Synthesis ranks one row
-- per contribution and writes each row's viability back to the row of the
-- same analyzer, so the key must include it: a per-pair key would make two
-- synthesis rows target one table row. There is no DEFAULT, so a writer that
-- omits the analyzer fails. The only CHECK forbids the empty string, which
-- would otherwise pass NOT NULL and key a nameless contribution; there is no
-- list of allowed values, because analyzers are extensible.
CREATE TABLE IF NOT EXISTS vote_summaries (
    job_id            TEXT NOT NULL REFERENCES jobs(job_id),
    source_id         TEXT NOT NULL,
    target_id         TEXT NOT NULL,
    analyzer_name     TEXT NOT NULL CHECK (analyzer_name <> ''),
    consensus         TEXT NOT NULL,
    confidence        DOUBLE PRECISION NOT NULL,
    viability         DOUBLE PRECISION NOT NULL,
    tenant_id         TEXT NOT NULL REFERENCES tenants(tenant_id),
    PRIMARY KEY (job_id, source_id, target_id, analyzer_name)
);

ALTER TABLE vote_summaries ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON vote_summaries
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON vote_summaries TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS requires_candidates (
    tenant_id        TEXT NOT NULL,
    job_id           TEXT NOT NULL,
    source_id        TEXT NOT NULL,
    target_id        TEXT NOT NULL,
    aggregate_score  REAL NOT NULL,
    provenance       JSONB NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, job_id, source_id, target_id)
);

CREATE INDEX idx_requires_candidates_job ON requires_candidates(tenant_id, job_id);

ALTER TABLE requires_candidates ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON requires_candidates
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON requires_candidates TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS requires_votes (
    tenant_id        TEXT NOT NULL,
    job_id           TEXT NOT NULL,
    source_id        TEXT NOT NULL,
    target_id        TEXT NOT NULL,
    model            TEXT NOT NULL,
    sample_index     INT NOT NULL,
    requires         BOOLEAN,
    justification    TEXT,
    confidence       TEXT,
    raw_response     TEXT,
    vote_weight      REAL NOT NULL DEFAULT 1.0,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, job_id, source_id, target_id, model, sample_index)
);

CREATE INDEX idx_requires_votes_pair ON requires_votes(tenant_id, job_id, source_id, target_id);

ALTER TABLE requires_votes ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON requires_votes
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON requires_votes TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS requires_consensus (
    tenant_id              TEXT NOT NULL,
    job_id                 TEXT NOT NULL,
    source_id              TEXT NOT NULL,
    target_id              TEXT NOT NULL,
    requires               BOOLEAN NOT NULL,
    confidence_fraction    REAL NOT NULL,
    unanimous              BOOLEAN NOT NULL,
    valid_vote_count       INT NOT NULL,
    total_vote_count       INT NOT NULL,
    total_weight           REAL NOT NULL,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, job_id, source_id, target_id)
);

CREATE INDEX idx_requires_consensus_decision ON requires_consensus(tenant_id, job_id, requires);

ALTER TABLE requires_consensus ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON requires_consensus
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON requires_consensus TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS analysis_results (
    tenant_id     TEXT        NOT NULL REFERENCES tenants(tenant_id),
    job_id        TEXT        NOT NULL REFERENCES jobs(job_id),
    analyzer_name TEXT        NOT NULL,
    result_data   JSONB       NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, job_id, analyzer_name)
);

ALTER TABLE analysis_results ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON analysis_results
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON analysis_results TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS relationship_candidates (
    tenant_id        TEXT        NOT NULL REFERENCES tenants(tenant_id),
    job_id           TEXT        NOT NULL REFERENCES jobs(job_id),
    source_id        TEXT        NOT NULL,
    target_id        TEXT        NOT NULL,
    similarity_score REAL        NOT NULL,             -- [0, 100] from embedding similarity matrix (see relationship.CandidatePair.SimilarityScore) -- NOTE: differs in scale from requires_candidates.aggregate_score, which is [0.0, 1.0]
    provenance       JSONB       NOT NULL DEFAULT '[]',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, job_id, source_id, target_id)
);

CREATE INDEX IF NOT EXISTS idx_relationship_candidates_job
    ON relationship_candidates (tenant_id, job_id);

ALTER TABLE relationship_candidates ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON relationship_candidates
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON relationship_candidates TO app_user;

-- ---------------------------------------------------------------------------
-- Completed jobs are immutable. Deletion is allowed only to members of
-- retention_purge, so retention can purge a completed job and its children.

CREATE OR REPLACE FUNCTION prevent_completed_job_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF OLD.status = 'completed' THEN
        RAISE EXCEPTION 'cannot modify job %: status is "completed". To retry, create a new job instead of resetting this one.',
            OLD.job_id
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION prevent_completed_job_delete()
RETURNS TRIGGER AS $$
BEGIN
    IF OLD.status = 'completed' THEN
        IF NOT pg_has_role(current_user, 'retention_purge', 'MEMBER') THEN
            RAISE EXCEPTION 'cannot delete job %: status is "completed". Completed jobs are retained for audit. See retention policy (ticket #34).',
                OLD.job_id
                USING ERRCODE = 'restrict_violation';
        END IF;
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER jobs_immutable_update
    BEFORE UPDATE ON jobs
    FOR EACH ROW EXECUTE FUNCTION prevent_completed_job_mutation();

CREATE TRIGGER jobs_immutable_delete
    BEFORE DELETE ON jobs
    FOR EACH ROW EXECUTE FUNCTION prevent_completed_job_delete();

CREATE OR REPLACE FUNCTION prevent_completed_job_child_mutation()
RETURNS TRIGGER AS $$
DECLARE
    parent_status TEXT;
BEGIN
    SELECT status INTO parent_status FROM jobs WHERE job_id = OLD.job_id;
    IF parent_status = 'completed' THEN
        RAISE EXCEPTION 'cannot modify % record: parent job % is "completed". Completed job data is immutable.',
            TG_TABLE_NAME, OLD.job_id
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION prevent_completed_job_child_delete()
RETURNS TRIGGER AS $$
DECLARE
    parent_status TEXT;
BEGIN
    SELECT status INTO parent_status FROM jobs WHERE job_id = OLD.job_id;
    IF parent_status = 'completed' THEN
        IF NOT pg_has_role(current_user, 'retention_purge', 'MEMBER') THEN
            RAISE EXCEPTION 'cannot delete % record: parent job % is "completed". Completed job data is immutable.',
                TG_TABLE_NAME, OLD.job_id
                USING ERRCODE = 'restrict_violation';
        END IF;
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER job_stages_immutable_update
    BEFORE UPDATE ON job_stages
    FOR EACH ROW EXECUTE FUNCTION prevent_completed_job_child_mutation();

CREATE TRIGGER job_stages_immutable_delete
    BEFORE DELETE ON job_stages
    FOR EACH ROW EXECUTE FUNCTION prevent_completed_job_child_delete();

CREATE TRIGGER vote_summaries_immutable_update
    BEFORE UPDATE ON vote_summaries
    FOR EACH ROW EXECUTE FUNCTION prevent_completed_job_child_mutation();

CREATE TRIGGER vote_summaries_immutable_delete
    BEFORE DELETE ON vote_summaries
    FOR EACH ROW EXECUTE FUNCTION prevent_completed_job_child_delete();

-- ============================================================================
-- Catalogs and their dependents
-- ============================================================================
-- Every catalog dependent is tied to a catalog of its own tenant. Foreign-key
-- checks ignore row-level security, and catalog_id is unique across all
-- tenants, so a single-column key would let a row of one tenant reference
-- another tenant's catalog. Referencing (catalog_id, tenant_id) makes the
-- database refuse that for every role, the owner included. catalog_id stays
-- the primary key; catalogs_catalog_tenant_key exists only as the target of
-- the composite foreign keys. ON DELETE is NO ACTION: catalog purge deletes
-- the dependents before the catalog.
--
-- Catalog document versions (#204): a catalog_documents row names a document
-- (the slug) a tenant tracks across versions and points at its current
-- version. Each version is an ordinary catalogs row; document_slug,
-- version_label, supersedes_catalog_id and link_method record which document
-- it belongs to, its label, the version it supersedes and how that link was
-- established. All four are nullable: a catalog imported without a document
-- is "unversioned". Their references are composite on (catalog_id,
-- tenant_id) like every other, and retiring a version re-points its
-- successor and the document before deleting the catalog.

CREATE TABLE IF NOT EXISTS catalogs (
    catalog_id        TEXT PRIMARY KEY,
    tenant_id         TEXT NOT NULL REFERENCES tenants(tenant_id),
    name              TEXT NOT NULL,
    version           TEXT NOT NULL,
    source_type       TEXT NOT NULL,
    object_path       TEXT NOT NULL,
    source_uri        TEXT,
    content_hash      TEXT,
    content_size      BIGINT,
    format            TEXT,
    output_hash       TEXT,
    extractor_name    TEXT,
    extractor_version TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    document_slug         TEXT,
    version_label         TEXT,
    supersedes_catalog_id TEXT,
    link_method           TEXT,
    CONSTRAINT catalogs_catalog_tenant_key UNIQUE (catalog_id, tenant_id),
    CONSTRAINT catalogs_link_method_check
        CHECK (link_method IN ('declared', 'metadata', 'name')),
    CONSTRAINT catalogs_supersedes_tenant_fkey
        FOREIGN KEY (supersedes_catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id)
);

ALTER TABLE catalogs ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON catalogs
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON catalogs TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS catalog_documents (
    tenant_id          TEXT NOT NULL REFERENCES tenants(tenant_id),
    document_slug      TEXT NOT NULL,
    current_catalog_id TEXT NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, document_slug),
    -- Mirrors the slug regex the import path validates. Postgres ARE's $
    -- anchors at the true end of the string, so a trailing newline fails.
    CONSTRAINT catalog_documents_slug_check CHECK (document_slug ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    CONSTRAINT catalog_documents_current_tenant_fkey
        FOREIGN KEY (current_catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id)
);

ALTER TABLE catalog_documents ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON catalog_documents
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON catalog_documents TO app_user;

-- ---------------------------------------------------------------------------

-- classifications needs no tenant in its key: its rows are write-once, so no
-- upsert can take one over, and the composite foreign key binds its
-- catalog_id to one tenant.
CREATE TABLE IF NOT EXISTS classifications (
    catalog_id TEXT NOT NULL,
    control_id TEXT NOT NULL,
    type       TEXT NOT NULL,
    level      TEXT NOT NULL,
    tenant_id  TEXT NOT NULL REFERENCES tenants(tenant_id),
    PRIMARY KEY (catalog_id, control_id, type),
    CONSTRAINT classifications_catalog_tenant_fkey
        FOREIGN KEY (catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id)
);

ALTER TABLE classifications ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON classifications
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON classifications TO app_user;

CREATE OR REPLACE FUNCTION prevent_classification_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF NOT pg_has_role(current_user, 'retention_purge', 'MEMBER') THEN
        RAISE EXCEPTION 'cannot modify classification (catalog_id=%, control_id=%, type=%): classifications are write-once. Insert a new version instead.',
            OLD.catalog_id, OLD.control_id, OLD.type
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER classifications_immutable_update
    BEFORE UPDATE ON classifications
    FOR EACH ROW EXECUTE FUNCTION prevent_classification_mutation();

CREATE TRIGGER classifications_immutable_delete
    BEFORE DELETE ON classifications
    FOR EACH ROW EXECUTE FUNCTION prevent_classification_mutation();

-- ---------------------------------------------------------------------------

-- The vector column is model-agnostic (dimensionless): a bare `vector` with no
-- fixed width, so embeddings of any model's dimensionality coexist in one table.
-- A fixed width (e.g. vector(2000)) was rejected — see
-- docs/dev/adr/0001-model-agnostic-embedding-storage.md. The ivfflat index
-- requires a fixed dimension, so it is deliberately omitted; every <=> query is
-- model-scoped (single width per query), so similarity falls back to an exact
-- scan, which is correct at current scale. When scale demands ANN, add per-model
-- partial expression indexes per deployment (see docs/dev/embeddings.md).
--
-- The key includes tenant_id so one tenant's upsert can never collide with
-- another tenant's row (as the owner it would take the row over; under RLS
-- it would fail with an opaque policy error). tenant_id leads so the key
-- serves the tenant-scoped reads; the composite foreign key is what ties
-- each catalog_id to one tenant, so the tenant column adds no uniqueness.
CREATE TABLE IF NOT EXISTS embeddings (
    catalog_id TEXT NOT NULL,
    control_id TEXT NOT NULL,
    model      TEXT NOT NULL,
    vector     vector NOT NULL,
    tenant_id  TEXT NOT NULL REFERENCES tenants(tenant_id),
    PRIMARY KEY (tenant_id, catalog_id, control_id, model),
    CONSTRAINT embeddings_catalog_tenant_fkey
        FOREIGN KEY (catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id)
);

ALTER TABLE embeddings ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON embeddings
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON embeddings TO app_user;

-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS controls (
    tenant_id     TEXT NOT NULL REFERENCES tenants(tenant_id),
    control_id    TEXT NOT NULL,
    catalog_id    TEXT NOT NULL,
    identifier    TEXT NOT NULL,
    title         TEXT,
    statement     TEXT,
    class         TEXT,
    parent_id     TEXT,
    group_id      TEXT,
    container_key TEXT,
    props         JSONB,
    search_vector TSVECTOR GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(title, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(statement, '')), 'B') ||
        setweight(to_tsvector('english', coalesce(identifier, '')), 'A')
    ) STORED,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, control_id),
    CONSTRAINT controls_catalog_tenant_fkey
        FOREIGN KEY (catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id)
);

CREATE INDEX idx_controls_catalog ON controls(catalog_id);
CREATE INDEX idx_controls_parent ON controls(parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX idx_controls_class ON controls(class);
CREATE INDEX idx_controls_search ON controls USING GIN(search_vector);

ALTER TABLE controls ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON controls
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE, DELETE ON controls TO app_user;

-- ---------------------------------------------------------------------------
-- catalog_containers holds the grouping nodes of a catalog's structure (an
-- OSCAL group, a ReqIF chapter, a SysML package). They are not controls: a
-- row in controls is something a control mapping can name, a container only
-- groups. container_key is a position key assigned by the parser
-- ("g" + 1-based sibling ordinals joined by "."), unique within the catalog;
-- parent_key is NULL for a top-level container. controls.container_key names
-- the innermost container of a grouped control. Same shape as controls:
-- tenant-scoped by RLS, and tied to its own tenant's catalog by the composite
-- foreign key, so a row can never reference another tenant's catalog (#260).

CREATE TABLE IF NOT EXISTS catalog_containers (
    tenant_id     TEXT NOT NULL REFERENCES tenants(tenant_id),
    catalog_id    TEXT NOT NULL,
    container_key TEXT NOT NULL,
    identifier    TEXT NOT NULL DEFAULT '',
    title         TEXT NOT NULL DEFAULT '',
    label         TEXT NOT NULL DEFAULT '',
    prose         TEXT NOT NULL DEFAULT '',
    parent_key    TEXT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, catalog_id, container_key),
    CONSTRAINT catalog_containers_catalog_tenant_fkey
        FOREIGN KEY (catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id)
);

ALTER TABLE catalog_containers ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON catalog_containers
    USING (tenant_id = current_setting('app.current_tenant', true));

-- The application connects as the restricted role app_user, never as the
-- schema owner, so row-level security binds it: it can only touch the rows of
-- the tenant it sets in app.current_tenant. Grants are the minimum the import
-- needs; never TRUNCATE, ALTER or TRIGGER.
GRANT SELECT, INSERT, UPDATE, DELETE ON catalog_containers TO app_user;

-- ============================================================================
-- LLM result reuse (#243)
-- ============================================================================
-- llm_result_cache holds, per tenant and analyzer, the newest result of each
-- distinct LLM request (cache_key, pkg/resultcache.Key). It is derived and
-- regenerable: retention purges it with the job that produced it and with
-- either catalog whose text the request carried, and never archives it.
-- result is TEXT, not JSONB: JSONB rewrites the bytes, and a hit is verified
-- by the SHA-256 of the exact bytes its producer stored.
--
-- job_cache_entries and job_cache_stats are each job's audit record of its
-- cache use: what it wrote, what it reused (with the producer) and per-stage
-- counts and observed models. A job's attestation pins them per analyzer, so
-- they are append-only: app_user may only SELECT and INSERT, and the
-- triggers refuse UPDATE and DELETE except to retention_purge members (the
-- classifications pattern) and refuse TRUNCATE to everyone. Entries are a
-- set of facts (every identifying column is in the key; writers use ON
-- CONFLICT DO NOTHING), so a rerun of a stage recording the same fact is a
-- no-op; a stats row is appended per completed stage run (seq orders them).
-- producer_job_id has no foreign key: purging a producer must not be
-- blocked by its consumers' entries, which stay as facts.
--
-- attempt names the stage run that recorded a row (the engine makes a UUID
-- per run; pkg/resultcache.MaxAttemptBytes bounds it), and a cache row's
-- producer_attempt names the run that stored it (a put replaces it with the
-- row). A cache checkpoint signs one attempt's manifest, and a cached
-- result is verified only against the signed manifest of the attempt that
-- stored it, so rows planted under any other attempt, even while the job
-- runs, are never trusted. The same fact recorded by two attempts is two
-- rows.
--
-- Every table references (job_id, tenant_id) and (catalog_id, tenant_id), so
-- the database refuses a row naming another tenant's job or catalog for every
-- role, the owner included.
--
-- The grants are the restricted app_user's minimum (see "Roles"): it is the
-- role whose tenant isolation RLS enforces, so it gets only what
-- pkg/resultcache/pgstore runs. Put upserts the cache row (SELECT, INSERT,
-- UPDATE; no DELETE: only retention removes rows, as purge_user).

CREATE TABLE IF NOT EXISTS llm_result_cache (
    tenant_id         TEXT        NOT NULL REFERENCES tenants(tenant_id),
    analyzer          TEXT        NOT NULL CHECK (analyzer <> ''),
    cache_key         TEXT        NOT NULL CHECK (cache_key ~ '^[0-9a-f]{64}$'),
    result            TEXT        NOT NULL CHECK (result <> ''),
    response_model    TEXT        NOT NULL CHECK (response_model <> ''),
    job_id            TEXT        NOT NULL,
    producer_attempt  TEXT        NOT NULL CHECK (octet_length(producer_attempt) BETWEEN 1 AND 64),
    source_catalog_id TEXT        NOT NULL,
    target_catalog_id TEXT        NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, analyzer, cache_key),
    CONSTRAINT llm_result_cache_job_tenant_fkey
        FOREIGN KEY (job_id, tenant_id) REFERENCES public.jobs (job_id, tenant_id),
    CONSTRAINT llm_result_cache_source_catalog_tenant_fkey
        FOREIGN KEY (source_catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id),
    CONSTRAINT llm_result_cache_target_catalog_tenant_fkey
        FOREIGN KEY (target_catalog_id, tenant_id) REFERENCES public.catalogs (catalog_id, tenant_id)
);

CREATE INDEX idx_llm_result_cache_job ON llm_result_cache (job_id);
CREATE INDEX idx_llm_result_cache_source_catalog ON llm_result_cache (source_catalog_id);
CREATE INDEX idx_llm_result_cache_target_catalog ON llm_result_cache (target_catalog_id);

ALTER TABLE llm_result_cache ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON llm_result_cache
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT, UPDATE ON llm_result_cache TO app_user;

CREATE TABLE IF NOT EXISTS job_cache_entries (
    tenant_id       TEXT        NOT NULL REFERENCES tenants(tenant_id),
    job_id          TEXT        NOT NULL,
    analyzer        TEXT        NOT NULL CHECK (analyzer <> ''),
    attempt         TEXT        NOT NULL CHECK (octet_length(attempt) BETWEEN 1 AND 64),
    task_id         TEXT        NOT NULL CHECK (task_id <> ''),
    cache_key       TEXT        NOT NULL CHECK (cache_key ~ '^[0-9a-f]{64}$'),
    result_digest   TEXT        NOT NULL CHECK (result_digest ~ '^sha256:[0-9a-f]{64}$'),
    role            TEXT        NOT NULL CHECK (role IN ('hit', 'write')),
    producer_job_id TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT job_cache_entries_producer_check CHECK ((role = 'hit') = (producer_job_id <> '')),
    PRIMARY KEY (tenant_id, job_id, analyzer, attempt, task_id, role, cache_key, result_digest, producer_job_id),
    CONSTRAINT job_cache_entries_job_tenant_fkey
        FOREIGN KEY (job_id, tenant_id) REFERENCES public.jobs (job_id, tenant_id)
);

-- Serves the lookup's join to the producer's trusted entries (its writes).
-- The primary key's prefix serves the per-attempt manifest.
CREATE INDEX idx_job_cache_entries_key
    ON job_cache_entries (tenant_id, job_id, analyzer, cache_key);
CREATE INDEX idx_job_cache_entries_job ON job_cache_entries (job_id);

ALTER TABLE job_cache_entries ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON job_cache_entries
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT ON job_cache_entries TO app_user;

CREATE TABLE IF NOT EXISTS job_cache_stats (
    seq        BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id  TEXT        NOT NULL REFERENCES tenants(tenant_id),
    job_id     TEXT        NOT NULL,
    analyzer   TEXT        NOT NULL CHECK (analyzer <> ''),
    attempt    TEXT        NOT NULL CHECK (octet_length(attempt) BETWEEN 1 AND 64),
    mode       TEXT        NOT NULL CHECK (mode IN ('enabled', 'bypassed', 'disabled', 'skipped')),
    reason     TEXT        NOT NULL DEFAULT '',
    models     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    tasks      INTEGER     NOT NULL CHECK (tasks >= 0),
    hits       INTEGER     NOT NULL CHECK (hits >= 0),
    dispatched INTEGER     NOT NULL CHECK (dispatched >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT job_cache_stats_counts_check CHECK (hits + dispatched <= tasks),
    CONSTRAINT job_cache_stats_job_tenant_fkey
        FOREIGN KEY (job_id, tenant_id) REFERENCES public.jobs (job_id, tenant_id)
);

-- Summaries read each analyzer's latest row; the manifest one attempt's.
CREATE INDEX idx_job_cache_stats_job ON job_cache_stats (tenant_id, job_id, analyzer, seq);
CREATE INDEX idx_job_cache_stats_attempt ON job_cache_stats (tenant_id, job_id, analyzer, attempt, seq);

ALTER TABLE job_cache_stats ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON job_cache_stats
    USING (tenant_id = current_setting('app.current_tenant', true));

GRANT SELECT, INSERT ON job_cache_stats TO app_user;

CREATE OR REPLACE FUNCTION prevent_cache_audit_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF NOT pg_has_role(current_user, 'retention_purge', 'MEMBER') THEN
        RAISE EXCEPTION 'cannot % % row of job %: the result-cache audit record is append-only because the job''s attestation pins it. To get a fresh record, start a new job (crosscodex run start ... --no-cache); retention purges these rows with their job.',
            lower(TG_OP), TG_TABLE_NAME, OLD.job_id
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

-- A job's audit record is frozen once the job stops running: the BEFORE
-- INSERT triggers below refuse a row unless its job is 'running'. Every
-- engine write happens in that status (the executor sets it before any
-- stage runs, and run retry and the shutdown resume both run a 'running'
-- job), so the only rows refused are ones written outside a run: without
-- this, a holder of app_user's credentials could append a write digest to a
-- completed producer (forging a hit after editing its cached result) or a
-- stats row that makes a finished job look fresh.
--
-- SECURITY INVOKER on purpose: the read of jobs runs under the caller's RLS,
-- so a job the caller cannot see (another tenant's, or another user's when
-- app.current_user is set) counts as absent and is refused; a definer would
-- see past RLS and need its own tenant checks. search_path is pinned with
-- pg_temp last and jobs is schema-qualified, so a temporary table named jobs
-- cannot stand in for it. FOR SHARE holds the job row until the insert
-- commits, so the job cannot leave 'running' between the check and the
-- write. retention_purge needs no exemption: retention only deletes. A job
-- the caller cannot see raises foreign_key_violation (what the foreign key
-- would raise) and a job that is not running restrict_violation, so
-- pkg/resultcache/pgstore classifies the refusal by SQLSTATE alone.
CREATE OR REPLACE FUNCTION require_running_job_for_cache_record()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    job_status TEXT;
BEGIN
    SELECT j.status INTO job_status
    FROM public.jobs j
    WHERE j.job_id = NEW.job_id AND j.tenant_id = NEW.tenant_id
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'cannot add a % row for job %: no such job is visible in this tenant. Result-cache records are written only for a running job of the current tenant.',
            TG_TABLE_NAME, NEW.job_id
            USING ERRCODE = 'foreign_key_violation';
    END IF;
    IF job_status <> 'running' THEN
        RAISE EXCEPTION 'cannot add a % row for job %: its status is "%". Result-cache records are written only while the job runs; to recompute, start a new job (crosscodex run start ... --no-cache).',
            TG_TABLE_NAME, NEW.job_id, job_status
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER job_cache_entries_running_job_only
    BEFORE INSERT ON job_cache_entries
    FOR EACH ROW EXECUTE FUNCTION require_running_job_for_cache_record();

CREATE TRIGGER job_cache_stats_running_job_only
    BEFORE INSERT ON job_cache_stats
    FOR EACH ROW EXECUTE FUNCTION require_running_job_for_cache_record();

CREATE TRIGGER job_cache_entries_immutable_update
    BEFORE UPDATE ON job_cache_entries
    FOR EACH ROW EXECUTE FUNCTION prevent_cache_audit_mutation();

CREATE TRIGGER job_cache_entries_immutable_delete
    BEFORE DELETE ON job_cache_entries
    FOR EACH ROW EXECUTE FUNCTION prevent_cache_audit_mutation();

CREATE TRIGGER job_cache_entries_refuse_truncate
    BEFORE TRUNCATE ON job_cache_entries
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'job_cache_entries is append-only because job attestations pin it, so TRUNCATE is refused. Retention purges the rows of each expired job.');

CREATE TRIGGER job_cache_stats_immutable_update
    BEFORE UPDATE ON job_cache_stats
    FOR EACH ROW EXECUTE FUNCTION prevent_cache_audit_mutation();

CREATE TRIGGER job_cache_stats_immutable_delete
    BEFORE DELETE ON job_cache_stats
    FOR EACH ROW EXECUTE FUNCTION prevent_cache_audit_mutation();

CREATE TRIGGER job_cache_stats_refuse_truncate
    BEFORE TRUNCATE ON job_cache_stats
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'job_cache_stats is append-only because job attestations pin it, so TRUNCATE is refused. Retention purges the rows of each expired job.');

-- ============================================================================
-- Retention
-- ============================================================================
-- retention_holds tracks active legal or compliance holds that prevent purge
-- of matching rows. A hold is active while released_at IS NULL; releasing it
-- sets released_at and released_by, but keeps the row for audit purposes.
--
-- The partial unique index enforces that at most one active hold may carry a
-- given name at any time, while allowing multiple released holds with the
-- same name across time.
--
-- tenant_id is NULLABLE: a NULL tenant_id is a GLOBAL hold that applies to
-- all tenants (mirrors HoldScope wildcard semantics in pkg/retention/hold.go).
-- The USING clause therefore lets a tenant see its own holds AND global
-- holds, so a global hold correctly blocks every tenant's purge. The WITH
-- CHECK clause is STRICTER: it forbids app_user from INSERTing/UPDATEing a
-- row for any tenant other than the current one (and forbids creating global
-- NULL-tenant holds via app_user) — global holds are a privileged-path
-- concept, never created over the tenant-scoped admin API.

CREATE TABLE IF NOT EXISTS public.retention_holds (
    id              UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT        NOT NULL,
    tenant_id       TEXT        NULL,
    created_before  TIMESTAMPTZ NULL,
    job_id          TEXT        NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by      TEXT        NOT NULL,
    expires_at      TIMESTAMPTZ NULL,
    released_at     TIMESTAMPTZ NULL,
    released_by     TEXT        NULL
);

-- Hold names are unique per tenant among active (unreleased) holds. A name
-- unique across ALL tenants would let a tenant whose create failed with "name
-- in use" learn that another tenant held that name (a cross-tenant existence
-- oracle), and let one tenant block another's hold names. Global holds
-- (tenant_id NULL, created only on a privileged path) keep their own
-- uniqueness among global holds. A tenant hold and a global hold may share a
-- name; releasing by name touches only the tenant's own hold
-- (pkg/retention pgHoldStore.Release filters on tenant_id).
CREATE UNIQUE INDEX IF NOT EXISTS retention_holds_tenant_name_active_uidx
    ON public.retention_holds (tenant_id, name)
    WHERE released_at IS NULL AND tenant_id IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS retention_holds_global_name_active_uidx
    ON public.retention_holds (name)
    WHERE released_at IS NULL AND tenant_id IS NULL;

ALTER TABLE public.retention_holds ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON public.retention_holds
    USING (
        tenant_id = current_setting('app.current_tenant', true)
        OR tenant_id IS NULL
    )
    WITH CHECK (
        tenant_id = current_setting('app.current_tenant', true)
    );

GRANT SELECT, INSERT, UPDATE, DELETE ON public.retention_holds TO app_user;

-- purge_user may read and delete exactly what retention purges: a completed
-- job with its children (FK children without cascade, plus
-- requires_candidates, which is associated by job_id without an FK), and a
-- catalog with its dependents. Tables without an immutability delete trigger
-- need only the grant; the others also rely on retention_purge membership.
GRANT USAGE ON SCHEMA public TO purge_user;
GRANT SELECT, DELETE ON public.jobs                    TO purge_user;
GRANT SELECT, DELETE ON public.job_stages              TO purge_user;
GRANT SELECT, DELETE ON public.job_stage_progress      TO purge_user;
GRANT SELECT, DELETE ON public.catalogs                TO purge_user;
GRANT SELECT, DELETE ON public.classifications         TO purge_user;
GRANT SELECT, DELETE ON public.embeddings              TO purge_user;
GRANT SELECT, DELETE ON public.vote_summaries          TO purge_user;
GRANT SELECT, DELETE ON public.analysis_results        TO purge_user;
GRANT SELECT, DELETE ON public.relationship_candidates TO purge_user;
GRANT SELECT, DELETE ON public.controls                TO purge_user;
GRANT SELECT, DELETE ON public.catalog_containers      TO purge_user;
GRANT SELECT, DELETE ON public.requires_candidates     TO purge_user;
GRANT SELECT, DELETE ON public.llm_result_cache        TO purge_user;
GRANT SELECT, DELETE ON public.job_cache_entries       TO purge_user;
GRANT SELECT, DELETE ON public.job_cache_stats         TO purge_user;

-- purge_user (retention purge and catalog retire) takes a catalog out of its
-- document's version chain before deleting it: it reads catalog_documents to
-- refuse a document's current version, and re-points the successor's
-- supersedes_catalog_id to the deleted version's predecessor (see
-- unlinkCatalogVersion in pkg/retention/purge.go). It gets exactly that: no
-- write on catalog_documents, and UPDATE on that one column of catalogs.
GRANT SELECT ON public.catalog_documents TO purge_user;
GRANT UPDATE (supersedes_catalog_id) ON public.catalogs TO purge_user;

-- ============================================================================
-- Artifact pair verdicts
-- ============================================================================
-- artifact_pair_verdicts is the work queue and verdict record for SAME_AS
-- candidates between ArtifactGroup nodes (issue #170). The reconciler
-- enqueues token-overlap matches; `crosscodexd admin adjudicate artifacts`
-- leases pending rows, runs an LLM panel and records the verdict. The graph
-- is a projection of this table, never the other way round.
--
-- determination_type ranks authority: human > llm_panel > token_overlap.
-- Automation never leases or overwrites a human row (#180's `decide` writes
-- them); projection passes do project human rows into the graph.
--
-- low_group_id < high_group_id is compared under COLLATE "C" so the check
-- matches Go's byte-wise string order whatever the database collation.
--
-- Verdicts are permanent judgements: the tenant foreign key is RESTRICT and
-- DELETE and TRUNCATE are refused for every role.
CREATE TABLE IF NOT EXISTS artifact_pair_verdicts (
    tenant_id          TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE RESTRICT,
    pair_key           TEXT NOT NULL,
    low_group_id       TEXT NOT NULL,
    high_group_id      TEXT NOT NULL,
    candidate_edge_id  TEXT NOT NULL,
    similarity_score   DOUBLE PRECISION NOT NULL,
    context            JSONB NOT NULL,
    status             TEXT NOT NULL DEFAULT 'pending',
    determination_type TEXT NOT NULL DEFAULT 'token_overlap',
    determined_by      TEXT NOT NULL,
    confidence         DOUBLE PRECISION,
    evidence           JSONB,
    dissent            JSONB,
    graph_applied      BOOLEAN NOT NULL DEFAULT false,
    attempts           INT NOT NULL DEFAULT 0,
    next_attempt_at    TIMESTAMPTZ NOT NULL,
    leased_until       TIMESTAMPTZ,
    last_error         TEXT,
    created_at         TIMESTAMPTZ NOT NULL,
    decided_at         TIMESTAMPTZ,
    -- A projection pass holds a decided row until this time while it writes
    -- the verdict to the graph; no other pass projects the row meanwhile, so
    -- a newer verdict is never projected before an older one's graph writes.
    -- NULL or past: unclaimed.
    projection_claimed_until TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, pair_key),
    CONSTRAINT artifact_pair_verdicts_order
        CHECK (low_group_id COLLATE "C" < high_group_id COLLATE "C"),
    CONSTRAINT artifact_pair_verdicts_status
        CHECK (status IN ('pending', 'confirmed', 'rejected', 'undecided', 'abandoned')),
    CONSTRAINT artifact_pair_verdicts_determination
        CHECK (determination_type IN ('token_overlap', 'llm_panel', 'human')),
    CONSTRAINT artifact_pair_verdicts_context_object
        CHECK (jsonb_typeof(context) = 'object'),
    CONSTRAINT artifact_pair_verdicts_evidence_object
        CHECK (evidence IS NULL OR jsonb_typeof(evidence) = 'object'),
    CONSTRAINT artifact_pair_verdicts_dissent_object
        CHECK (dissent IS NULL OR jsonb_typeof(dissent) = 'object')
);

-- Serves the adjudicator's lease query and, through its (tenant_id, status)
-- prefix, the reconciler's closed-pair load and the dry-run counts.
CREATE INDEX IF NOT EXISTS idx_artifact_pair_verdicts_queue
    ON artifact_pair_verdicts (tenant_id, status, next_attempt_at);

ALTER TABLE artifact_pair_verdicts ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON artifact_pair_verdicts
    USING (tenant_id = current_setting('app.current_tenant', true));

-- No DELETE: verdicts are a permanent record; nothing in the app removes one.
GRANT SELECT, INSERT, UPDATE ON artifact_pair_verdicts TO app_user;

CREATE TRIGGER artifact_pair_verdicts_refuse_delete
    BEFORE DELETE ON public.artifact_pair_verdicts
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'artifact_pair_verdicts rows are permanent judgements and are never deleted. To retire a tenant run ''crosscodexd admin tenant delete'' (soft delete); to retire a reviewer run ''crosscodexd admin reviewer delete''.');
CREATE TRIGGER artifact_pair_verdicts_refuse_truncate
    BEFORE TRUNCATE ON public.artifact_pair_verdicts
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'artifact_pair_verdicts rows are permanent judgements and are never deleted, so TRUNCATE is refused. To retire a tenant run ''crosscodexd admin tenant delete'' (soft delete); to retire a reviewer run ''crosscodexd admin reviewer delete''.');

-- ============================================================================
-- Edge cleaning findings and decisions
-- ============================================================================
-- edge_findings holds the current state of each finding a cleaning pass
-- raised over accumulated mapping edges (issue #272). finding_id is
-- cleaning.FindingID: the hex SHA-256 of the signal and its subject key, the
-- verdicts the finding concerns or, for stale_prompt and stale_model, the job
-- named in evidence, so a re-run upserts the row instead of duplicating it.
-- targets and edge_ids list what a retire removes; for a job-level finding
-- they grow with the job, so the application bounds them by jsonb's own limit
-- rather than the evidence bound. The graph is a projection of these rows:
-- graph_applied is false until a run's or decision's edge changes are written.
--
-- edge_cleaning_runs is the append-only record of every applied cleaning
-- run, kept whether or not the run retires anything (issue #290), so every
-- status a run set traces to a signed record. plan is the canonical plan
-- (scope, effective policy, each finding's change) byte for byte, plan_token
-- its hex SHA-256, and attestation the run's signed cleaning.run in-toto link,
-- whose material digest is plan_token. A plan token is not unique: a later
-- run can make the same changes from the same state, so applied_at is part of
-- the key.
--
-- edge_finding_decisions is the append-only record of every decision:
-- decided_by is 'policy' (run_id holds the run's plan token, decided_at its
-- applied_at, and the pair references the run) or a reviewer ID (run_id
-- NULL); request is the canonical request and attestation its signed in-toto
-- link, both stored byte for byte.
--
-- A cleaning reprojection (crosscodexd admin ... --reproject) marks findings
-- whose verdicts no longer exist in the graph as 'stale' rather than deleting
-- them. Only the reprojection records that verdict, as decided_by
-- 'reproject', and it records nothing else, so the two are tied by a CHECK.
--
-- app_user is a restricted role so that a compromised daemon cannot rewrite
-- which run or who decided what: it may read, insert and update findings
-- (never delete them) but only read and append runs and decisions, and the
-- refusal triggers on edge_cleaning_runs and edge_finding_decisions hold for
-- every role, the owner included.
CREATE TABLE IF NOT EXISTS edge_findings (
    tenant_id      TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE RESTRICT,
    finding_id     TEXT NOT NULL,
    signal         TEXT NOT NULL CHECK (signal IN ('equivalence_fanout', 'cross_job_contradiction', 'low_agreement',
                                                   'conflicts_with', 'stale_prompt', 'stale_model')),
    source_catalog TEXT NOT NULL,
    target_catalog TEXT NOT NULL,
    evidence       JSONB NOT NULL,
    evidence_hash  TEXT NOT NULL,
    concerns       JSONB NOT NULL,
    targets        JSONB NOT NULL,
    edge_ids       JSONB NOT NULL,
    status         TEXT NOT NULL CHECK (status IN ('reported', 'pending', 'retired', 'dismissed', 'restored', 'cleared', 'stale')),
    graph_applied  BOOLEAN NOT NULL DEFAULT true,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, finding_id)
);

ALTER TABLE edge_findings ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON edge_findings
    USING (tenant_id = current_setting('app.current_tenant', true));

-- No DELETE: a finding that is no longer detected becomes 'cleared'.
GRANT SELECT, INSERT, UPDATE ON edge_findings TO app_user;

CREATE TABLE IF NOT EXISTS edge_cleaning_runs (
    tenant_id   TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE RESTRICT,
    plan_token  TEXT NOT NULL,
    plan        BYTEA NOT NULL,
    attestation BYTEA NOT NULL,
    applied_at  TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, plan_token, applied_at)
);

ALTER TABLE edge_cleaning_runs ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON edge_cleaning_runs
    USING (tenant_id = current_setting('app.current_tenant', true));

-- SELECT and INSERT only: runs are never changed or removed.
GRANT SELECT, INSERT ON edge_cleaning_runs TO app_user;

CREATE TRIGGER edge_cleaning_runs_refuse_update
    BEFORE UPDATE OR DELETE ON public.edge_cleaning_runs
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'edge_cleaning_runs is an append-only record of applied cleaning runs; rows are never changed or removed. To change findings, apply a new run or record a reviewer decision.');
CREATE TRIGGER edge_cleaning_runs_refuse_truncate
    BEFORE TRUNCATE ON public.edge_cleaning_runs
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'edge_cleaning_runs is an append-only record of applied cleaning runs, so TRUNCATE is refused. To change findings, apply a new run or record a reviewer decision.');

CREATE TABLE IF NOT EXISTS edge_finding_decisions (
    tenant_id   TEXT NOT NULL,
    decision_id TEXT NOT NULL,
    finding_id  TEXT NOT NULL,
    verdict     TEXT NOT NULL CHECK (verdict IN ('retire', 'dismiss', 'restore', 'stale')),
    decided_by  TEXT NOT NULL,
    run_id      TEXT,
    rationale   TEXT NOT NULL,
    request     BYTEA NOT NULL,
    attestation BYTEA NOT NULL,
    decided_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, decision_id),
    FOREIGN KEY (tenant_id, finding_id) REFERENCES edge_findings (tenant_id, finding_id),
    -- A policy decision belongs to a recorded run; a reviewer's (run_id NULL)
    -- is not checked.
    FOREIGN KEY (tenant_id, run_id, decided_at) REFERENCES edge_cleaning_runs (tenant_id, plan_token, applied_at),
    -- A policy decision names the run that made it; a reviewer's names none.
    CONSTRAINT edge_finding_decisions_provenance CHECK ((decided_by = 'policy') = (run_id IS NOT NULL)),
    -- Only the reprojection records the 'stale' verdict, and it records
    -- nothing else.
    CONSTRAINT edge_finding_decisions_reproject CHECK ((verdict = 'stale') = (decided_by = 'reproject'))
);

-- Serves GetFinding's decision history and the foreign key's checks.
CREATE INDEX IF NOT EXISTS idx_edge_finding_decisions_finding
    ON edge_finding_decisions (tenant_id, finding_id, decided_at);

ALTER TABLE edge_finding_decisions ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON edge_finding_decisions
    USING (tenant_id = current_setting('app.current_tenant', true));

-- SELECT and INSERT only: decisions are never changed or removed.
GRANT SELECT, INSERT ON edge_finding_decisions TO app_user;

CREATE TRIGGER edge_finding_decisions_refuse_update
    BEFORE UPDATE OR DELETE ON public.edge_finding_decisions
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'edge_finding_decisions is an append-only record of who decided what; rows are never changed or removed. To reverse a decision record a new one (restore reverses a retire).');
CREATE TRIGGER edge_finding_decisions_refuse_truncate
    BEFORE TRUNCATE ON public.edge_finding_decisions
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'edge_finding_decisions is an append-only record of who decided what, so TRUNCATE is refused. To reverse a decision record a new one (restore reverses a retire).');

-- ============================================================================
-- Mapping votes, determinations and reviews
-- ============================================================================
-- Mapping feedback and determinations (issues #230, #291, #289). See
-- docs/dev/feedback-cleaning-results-spec.md.
--
-- mapping_votes is the append-only record of feedback on a job's mapping
-- (source_id, target_id in job_id): who voted, how, and the evidence they cite.
-- suggested_type is the relationship a 'refine' vote proposes and only a
-- 'refine' vote carries one.
--
-- mapping_determinations is the append-only record of every valid / invalid /
-- stale call on a mapping: decided_by is a reviewer ID or 'reproject' (outcome
-- 'stale'); request is the canonical request and attestation its signed
-- in-toto link, both stored byte for byte.
--
-- mapping_reviews holds the current determination of each mapping, so it is
-- upserted: determination_id names the determination that set it, edge_ids
-- the graph edges the determination changed and graph_applied is false until
-- those edge changes are written. The graph is a projection of these rows.
--
-- app_user is a restricted role so that a compromised daemon cannot rewrite
-- who voted or decided what: it may only read and append votes and
-- determinations, and read, insert and update reviews (never delete them).
-- Rows are never deleted because the record is the audit trail; to reverse a
-- determination record a new one. The refusal triggers hold for every role,
-- the owner included.
CREATE TABLE IF NOT EXISTS mapping_votes (
    tenant_id      TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE RESTRICT,
    vote_id        TEXT NOT NULL,
    mapping_id     TEXT NOT NULL,
    job_id         TEXT NOT NULL,
    source_id      TEXT NOT NULL,
    target_id      TEXT NOT NULL,
    voter          TEXT NOT NULL,
    vote_type      TEXT NOT NULL CHECK (vote_type IN ('agree', 'disagree', 'refine', 'escalate')),
    suggested_type TEXT,
    rationale      TEXT NOT NULL,
    evidence       JSONB NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, vote_id),
    -- Only a refine vote proposes a relationship type, and it must.
    CONSTRAINT mapping_votes_suggested_type CHECK ((vote_type = 'refine') = (suggested_type IS NOT NULL))
);

-- Serves the votes of one mapping in a job, per voter, oldest first.
CREATE INDEX IF NOT EXISTS idx_mapping_votes_mapping
    ON mapping_votes (tenant_id, job_id, mapping_id, voter, created_at);

ALTER TABLE mapping_votes ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON mapping_votes
    USING (tenant_id = current_setting('app.current_tenant', true));

-- SELECT and INSERT only: votes are never changed or removed.
GRANT SELECT, INSERT ON mapping_votes TO app_user;

CREATE TRIGGER mapping_votes_refuse_update
    BEFORE UPDATE OR DELETE ON public.mapping_votes
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'mapping_votes is an append-only record of who voted what; rows are never changed or removed. To change your view of a mapping record a new vote.');
CREATE TRIGGER mapping_votes_refuse_truncate
    BEFORE TRUNCATE ON public.mapping_votes
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'mapping_votes is an append-only record of who voted what, so TRUNCATE is refused. To change your view of a mapping record a new vote.');

CREATE TABLE IF NOT EXISTS mapping_determinations (
    tenant_id        TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE RESTRICT,
    determination_id TEXT NOT NULL,
    mapping_id       TEXT NOT NULL,
    job_id           TEXT NOT NULL,
    source_id        TEXT NOT NULL,
    target_id        TEXT NOT NULL,
    outcome          TEXT NOT NULL CHECK (outcome IN ('valid', 'invalid', 'stale')),
    decided_by       TEXT NOT NULL,
    rationale        TEXT NOT NULL,
    request          BYTEA NOT NULL,
    attestation      BYTEA NOT NULL,
    decided_at       TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, determination_id),
    -- Only the reprojection marks a mapping stale, and it records nothing else.
    CONSTRAINT mapping_determinations_reproject CHECK ((outcome = 'stale') = (decided_by = 'reproject'))
);

-- Serves a mapping's determination history and the reviews foreign key's checks.
CREATE INDEX IF NOT EXISTS idx_mapping_determinations_mapping
    ON mapping_determinations (tenant_id, mapping_id, decided_at);

ALTER TABLE mapping_determinations ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON mapping_determinations
    USING (tenant_id = current_setting('app.current_tenant', true));

-- SELECT and INSERT only: determinations are never changed or removed.
GRANT SELECT, INSERT ON mapping_determinations TO app_user;

CREATE TRIGGER mapping_determinations_refuse_update
    BEFORE UPDATE OR DELETE ON public.mapping_determinations
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change(
        'mapping_determinations is an append-only record of who decided what; rows are never changed or removed. To reverse a determination record a new one.');
CREATE TRIGGER mapping_determinations_refuse_truncate
    BEFORE TRUNCATE ON public.mapping_determinations
    FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change(
        'mapping_determinations is an append-only record of who decided what, so TRUNCATE is refused. To reverse a determination record a new one.');

CREATE TABLE IF NOT EXISTS mapping_reviews (
    tenant_id        TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE RESTRICT,
    mapping_id       TEXT NOT NULL,
    job_id           TEXT NOT NULL,
    source_id        TEXT NOT NULL,
    target_id        TEXT NOT NULL,
    status           TEXT NOT NULL CHECK (status IN ('valid', 'invalid', 'stale')),
    determination_id TEXT NOT NULL,
    decided_at       TIMESTAMPTZ NOT NULL,
    edge_ids         JSONB NOT NULL,
    graph_applied    BOOLEAN NOT NULL,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, mapping_id),
    FOREIGN KEY (tenant_id, determination_id) REFERENCES mapping_determinations (tenant_id, determination_id)
);

ALTER TABLE mapping_reviews ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON mapping_reviews
    USING (tenant_id = current_setting('app.current_tenant', true));

-- No DELETE: a reversed determination replaces the row's status.
GRANT SELECT, INSERT, UPDATE ON mapping_reviews TO app_user;

-- ---------------------------------------------------------------------------
-- mapping_cleaning_states is the one rule for what cleaning and reviewers have
-- done to a mapping (#230, #291): the verdicts a cleaning finding retired,
-- restored or marked stale (a finding's targets are JSON objects with job_id, source_id and
-- target_id, cleaning.VerdictKey),
-- and the mapping reviews that retired, marked stale or restored one
-- (a 'valid' review counts only when it changed edges, edge_ids not empty).
-- A mapping can appear several times; consumers pick the latest row by
-- (changed_at DESC, source, ref_id). security_invoker makes the view run with
-- the caller's row-level security, so tenant isolation holds through it.
CREATE VIEW mapping_cleaning_states WITH (security_invoker = true) AS
    SELECT f.tenant_id,
           t.key ->> 'job_id'        AS job_id,
           t.key ->> 'source_id'     AS source_id,
           t.key ->> 'target_id'     AS target_id,
           f.status                  AS state,
           'finding'                 AS source,
           f.finding_id              AS ref_id,
           f.updated_at              AS changed_at,
           f.graph_applied           AS graph_applied
    FROM edge_findings f
    CROSS JOIN LATERAL jsonb_array_elements(f.targets) AS t(key)
    WHERE f.status IN ('retired', 'restored', 'stale')
    UNION ALL
    SELECT r.tenant_id,
           r.job_id,
           r.source_id,
           r.target_id,
           CASE r.status WHEN 'invalid' THEN 'retired'
                         WHEN 'stale'   THEN 'stale'
                         ELSE 'restored' END AS state,
           'determination'                   AS source,
           r.determination_id                AS ref_id,
           r.decided_at                      AS changed_at,
           r.graph_applied                   AS graph_applied
    FROM mapping_reviews r
    WHERE r.status IN ('invalid', 'stale')
       OR (r.status = 'valid' AND r.edge_ids <> '[]'::jsonb);

GRANT SELECT ON mapping_cleaning_states TO app_user;

-- ============================================================================
-- Tenant administration
-- ============================================================================
-- These functions are tenant_admin's only access. They are SECURITY DEFINER,
-- so they and the tenant_graph_create trigger a tenant insert fires (not
-- DEFINER; ag_catalog.create_graph needs owner rights) run as the schema
-- owner.
--
-- Every function pins search_path with pg_temp last (PostgreSQL's guidance
-- for SECURITY DEFINER, so a caller's temporary table cannot shadow a
-- relation), schema-qualifies its tables, and has EXECUTE revoked from
-- PUBLIC, which PostgreSQL grants by default.
--
-- The functions rely on the owner bypassing RLS on tenants (RLS is enabled
-- but not FORCEd). If FORCE ROW LEVEL SECURITY is ever enabled,
-- tenant_is_active returns false for every tenant and provision_tenant
-- fails the policy check.

-- provision_tenant creates a tenant (and, via the trigger, its graph) or
-- renames an existing one, leaving its status alone. Returns true if it
-- inserted. It refuses the reserved 'hidden-' ID prefix and renaming a
-- deleted tenant. The ID regex must match pkg/tenant tenantIDPattern
-- exactly.
CREATE FUNCTION public.provision_tenant(p_id text, p_name text)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF p_id IS NULL OR p_id !~ '^[a-z][a-z0-9-]{1,50}[a-z0-9]$' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'tenant ID %L is invalid: it must be 3-52 characters, lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen. Choose an ID that matches',
            left(p_id, 64));
    END IF;
    IF p_name IS NULL OR p_name ~ '^\s*$' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'tenant %L: display name is empty; give the tenant a human-readable name', left(p_id, 64));
    END IF;
    IF p_name ~ '[\u0001-\u001F\u007F-\u009F]' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'tenant %L: display name contains a control character; use printable text only', left(p_id, 64));
    END IF;
    IF p_id LIKE 'hidden-%' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'tenant ID %L is invalid: tenant IDs starting with ''hidden-'' are reserved for pseudonyms of hidden tenants; choose another ID',
            left(p_id, 64));
    END IF;
    IF EXISTS (SELECT 1 FROM public.tenants WHERE tenant_id = p_id AND status = 'deleted') THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is deleted; nothing was changed. Restore it with ''crosscodexd admin tenant restore'' before renaming it', left(p_id, 64));
    END IF;

    INSERT INTO public.tenants (tenant_id, display_name) VALUES (p_id, p_name)
        ON CONFLICT (tenant_id) DO NOTHING;
    IF FOUND THEN
        RETURN true;
    END IF;

    -- The status filter closes the race with a concurrent delete_tenant
    -- between the check above and this UPDATE; tenants are never removed,
    -- so NOT FOUND here means exactly that.
    UPDATE public.tenants SET display_name = p_name WHERE tenant_id = p_id AND status <> 'deleted';
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L was deleted while it was being renamed; nothing was changed. Restore it with ''crosscodexd admin tenant restore'' before renaming it', left(p_id, 64));
    END IF;
    RETURN false;
END
$$;

-- set_tenant_status sets a tenant's status and returns the previous one.
-- Setting the current status is a no-op that still returns it. It refuses a
-- deleted tenant: only restore_tenant leaves 'deleted', so the delete and
-- restore events stay paired.
CREATE FUNCTION public.set_tenant_status(p_id text, p_status text)
RETURNS text
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_previous text;
BEGIN
    IF p_status IS NULL OR p_status NOT IN ('active', 'suspended') THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'tenant status %L is invalid: it must be ''active'' or ''suspended''', left(p_status, 64));
    END IF;

    SELECT status INTO v_previous FROM public.tenants WHERE tenant_id = p_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'tenant %L does not exist; nothing was changed. Create it with ''crosscodexd admin tenant create --tenant <id> --display-name <name>''',
            left(p_id, 64));
    END IF;
    IF v_previous = 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is deleted; nothing was changed. Run ''crosscodexd admin tenant restore --tenant %s --by <operator> --reason <text>'' first',
            left(p_id, 64), left(p_id, 64));
    END IF;

    UPDATE public.tenants SET status = p_status WHERE tenant_id = p_id;
    RETURN v_previous;
END
$$;

-- list_tenants returns every tenants row; it never touches child tables.
CREATE FUNCTION public.list_tenants()
RETURNS TABLE (tenant_id text, display_name text, status text, created_at timestamptz,
               deleted_at timestamptz, hidden boolean)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    -- A hidden tenant is shown only by its pseudonym; 'crosscodexd admin
    -- identity trace' maps it back.
    SELECT CASE WHEN t.hidden_at IS NULL THEN t.tenant_id ELSE t.pseudonym END,
           CASE WHEN t.hidden_at IS NULL THEN t.display_name ELSE '' END,
           t.status, t.created_at, t.deleted_at, t.hidden_at IS NOT NULL
    FROM public.tenants t
    ORDER BY 1
$$;

REVOKE ALL ON FUNCTION public.provision_tenant(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.set_tenant_status(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.list_tenants() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.provision_tenant(text, text) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.set_tenant_status(text, text) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.list_tenants() TO tenant_admin;

-- record_identity_event validates the operator input every action takes and
-- appends one event. It is not SECURITY DEFINER and no role may EXECUTE it:
-- only the definer functions below, running as the owner, call it.
--
-- The signed request must name this exact change, so a request signed for
-- one tenant or identity cannot be replayed against another. p_subject is
-- the identity the request names: p_identity for every action except
-- 'trace', whose request names the pseudonym being traced and, because the
-- operator does not know them yet, leaves kind and tenant_id empty.
CREATE FUNCTION public.record_identity_event(
    p_action text, p_kind text, p_tenant text, p_identity text, p_subject text,
    p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS void
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_req      jsonb;
    v_expected jsonb;
    v_differs  text;
BEGIN
    IF p_actor IS NULL OR p_actor ~ '^\s*$' OR octet_length(p_actor) > 256
       OR p_actor ~ '[\u0001-\u001F\u007F-\u009F]' OR p_actor <> btrim(p_actor) THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'actor (--by) must be 1-256 bytes of printable text without leading or trailing spaces; nothing was changed';
    END IF;
    IF p_reason IS NULL OR p_reason ~ '^\s*$' OR octet_length(p_reason) > 500
       OR p_reason ~ '[\u0001-\u001F\u007F-\u009F]' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'reason (--reason) must be 1-500 bytes of printable text; nothing was changed';
    END IF;
    IF p_attestation IS NULL OR octet_length(p_attestation) = 0 THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'identity change has no attestation; nothing was changed. Run it through crosscodexd admin, which signs every change';
    END IF;
    IF octet_length(p_request) > 4096 THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'identity request is larger than 4096 bytes; nothing was changed. Run it through crosscodexd admin, which builds a request of bounded size';
    END IF;
    IF octet_length(p_attestation) > 65536 THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'identity attestation is larger than 65536 bytes; nothing was changed. Run it through crosscodexd admin, which signs a single link';
    END IF;
    BEGIN
        v_req := convert_from(p_request, 'UTF8')::jsonb;
    EXCEPTION WHEN OTHERS THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'identity request is not valid UTF-8 JSON; nothing was changed. Run it through crosscodexd admin';
    END;
    v_expected := jsonb_build_object('action', p_action, 'actor', p_actor, 'reason', p_reason, 'identity_id', p_subject);
    IF p_action <> 'trace' THEN
        v_expected := v_expected || jsonb_build_object('kind', p_kind, 'tenant_id', p_tenant);
    END IF;
    SELECT string_agg(e.key, ', ' ORDER BY e.key) INTO v_differs
    FROM jsonb_each_text(v_expected) e
    WHERE v_req->>e.key IS DISTINCT FROM e.value;
    IF v_differs IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'signed identity request does not match the change: its %s %s; nothing was changed. Sign a new request for this change',
            v_differs, CASE WHEN strpos(v_differs, ',') > 0 THEN 'differ' ELSE 'differs' END);
    END IF;
    INSERT INTO public.identity_events
        (action, kind, tenant_id, identity_id, actor, reason, request, attestation)
    VALUES (p_action, p_kind, p_tenant, p_identity, p_actor, p_reason, p_request, p_attestation);
END
$$;
REVOKE ALL ON FUNCTION public.record_identity_event(text, text, text, text, text, text, text, bytea, bytea) FROM PUBLIC;

-- delete_tenant soft-deletes a tenant: its row, data and judgements stay,
-- and enter_tenant refuses it on every app path.
CREATE FUNCTION public.delete_tenant(p_id text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_status text;
BEGIN
    SELECT status INTO v_status FROM public.tenants WHERE tenant_id = p_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'tenant %L does not exist; nothing was changed. Check the ID with ''crosscodexd admin tenant list''', left(p_id, 64));
    END IF;
    IF v_status = 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is already deleted; nothing was changed. To bring it back run ''crosscodexd admin tenant restore''', left(p_id, 64));
    END IF;
    UPDATE public.tenants SET status = 'deleted', deleted_at = now(), deleted_by = p_actor WHERE tenant_id = p_id;
    PERFORM public.record_identity_event('delete', 'tenant', p_id, p_id, p_id, p_actor, p_reason, p_request, p_attestation);
END
$$;

-- restore_tenant brings a deleted, unhidden tenant back as suspended, so an
-- operator re-activates it deliberately with set_tenant_status.
CREATE FUNCTION public.restore_tenant(p_id text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_status text;
    v_hidden_at timestamptz;
BEGIN
    SELECT status, hidden_at INTO v_status, v_hidden_at FROM public.tenants WHERE tenant_id = p_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'tenant %L does not exist; nothing was changed. Check the ID with ''crosscodexd admin tenant list''', left(p_id, 64));
    END IF;
    IF v_status <> 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is not deleted (status %L); nothing was changed', left(p_id, 64), v_status);
    END IF;
    IF v_hidden_at IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is hidden; nothing was changed. Run ''crosscodexd admin tenant unhide'' first', left(p_id, 64));
    END IF;
    UPDATE public.tenants SET status = 'suspended', deleted_at = NULL, deleted_by = NULL WHERE tenant_id = p_id;
    PERFORM public.record_identity_event('restore', 'tenant', p_id, p_id, p_id, p_actor, p_reason, p_request, p_attestation);
END
$$;

-- hide_tenant shows a deleted tenant only by its pseudonym and returns it.
-- The pseudonym is 64 bits of a hash of a random UUID (sha256, not md5, so
-- it works under FIPS), is kept on unhide, and is reused on the next hide.
CREATE FUNCTION public.hide_tenant(p_id text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS text
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_status text;
    v_hidden_at timestamptz;
    v_pseudonym text;
BEGIN
    SELECT status, hidden_at INTO v_status, v_hidden_at FROM public.tenants WHERE tenant_id = p_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'tenant %L does not exist; nothing was changed. Check the ID with ''crosscodexd admin tenant list''', left(p_id, 64));
    END IF;
    IF v_status <> 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'only a deleted tenant can be hidden; tenant %L is %L. Delete it first with ''crosscodexd admin tenant delete''',
            left(p_id, 64), v_status);
    END IF;
    IF v_hidden_at IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is already hidden; nothing was changed', left(p_id, 64));
    END IF;
    UPDATE public.tenants
    SET pseudonym = COALESCE(pseudonym, 'hidden-tenant-' || left(encode(sha256(uuid_send(gen_random_uuid())), 'hex'), 16)),
        hidden_at = now()
    WHERE tenant_id = p_id
    RETURNING pseudonym INTO v_pseudonym;
    PERFORM public.record_identity_event('hide', 'tenant', p_id, p_id, p_id, p_actor, p_reason, p_request, p_attestation);
    RETURN v_pseudonym;
END
$$;

-- unhide_tenant shows a hidden tenant by its ID again; it stays deleted.
CREATE FUNCTION public.unhide_tenant(p_id text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_hidden_at timestamptz;
BEGIN
    SELECT hidden_at INTO v_hidden_at FROM public.tenants WHERE tenant_id = p_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'tenant %L does not exist; nothing was changed. Check the ID with ''crosscodexd admin tenant list''', left(p_id, 64));
    END IF;
    IF v_hidden_at IS NULL THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is not hidden; nothing was changed', left(p_id, 64));
    END IF;
    UPDATE public.tenants SET hidden_at = NULL WHERE tenant_id = p_id;
    PERFORM public.record_identity_event('unhide', 'tenant', p_id, p_id, p_id, p_actor, p_reason, p_request, p_attestation);
END
$$;

REVOKE ALL ON FUNCTION public.delete_tenant(text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.restore_tenant(text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.hide_tenant(text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.unhide_tenant(text, text, text, bytea, bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.delete_tenant(text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.restore_tenant(text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.hide_tenant(text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.unhide_tenant(text, text, text, bytea, bytea) TO tenant_admin;

-- add_reviewer registers a reviewer and returns true, or returns false when
-- the reviewer is already active (upsert over reject); both are recorded.
-- A deleted reviewer is refused: restore_reviewer brings it back.
--
-- On a deleted tenant, add_reviewer and restore_reviewer are refused, since
-- they would make a reviewer usable again; delete, hide and unhide stay
-- allowed so a deleted tenant's reviewers can still be retired and concealed.
CREATE FUNCTION public.add_reviewer(p_tenant text, p_reviewer text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_tenant_status text;
    v_status text;
    v_inserted boolean;
BEGIN
    -- FOR SHARE keeps delete_tenant from running until this commits.
    SELECT status INTO v_tenant_status FROM public.tenants WHERE tenant_id = p_tenant FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'tenant %L does not exist; nothing was changed. Check the ID with ''crosscodexd admin tenant list''', left(p_tenant, 64));
    END IF;
    IF v_tenant_status = 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is deleted; nothing was changed. To add reviewers, restore the tenant first with ''crosscodexd admin tenant restore''',
            left(p_tenant, 64));
    END IF;
    IF p_reviewer LIKE 'hidden-%' THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'reviewer ID %L is invalid: reviewer IDs starting with ''hidden-'' are reserved for pseudonyms of hidden reviewers; nothing was changed. Choose another ID',
            left(p_reviewer, 64));
    END IF;
    SELECT status INTO v_status FROM public.reviewers
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer FOR UPDATE;
    IF v_status = 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'reviewer %L of tenant %L is deleted; nothing was changed. Run ''crosscodexd admin reviewer restore'' instead',
            left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    BEGIN
        INSERT INTO public.reviewers (tenant_id, reviewer_id, created_by)
        VALUES (p_tenant, p_reviewer, p_actor)
        ON CONFLICT (tenant_id, reviewer_id) DO NOTHING;
        v_inserted := FOUND;
    EXCEPTION WHEN check_violation OR not_null_violation THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'reviewer ID must be 1-256 bytes of printable text without leading or trailing spaces; nothing was changed';
    END;
    PERFORM public.record_identity_event('add', 'reviewer', p_tenant, p_reviewer, p_reviewer, p_actor, p_reason, p_request, p_attestation);
    RETURN v_inserted;
END
$$;

-- delete_reviewer soft-deletes a reviewer: their verdicts stay, and
-- require_active_reviewer refuses them new ones.
CREATE FUNCTION public.delete_reviewer(p_tenant text, p_reviewer text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_status text;
BEGIN
    SELECT status INTO v_status FROM public.reviewers
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'reviewer %L is not registered for tenant %L; nothing was changed. Register them with ''crosscodexd admin reviewer add''',
            left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    IF v_status = 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'reviewer %L of tenant %L is already deleted; nothing was changed. To bring them back run ''crosscodexd admin reviewer restore''',
            left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    UPDATE public.reviewers SET status = 'deleted', deleted_at = now(), deleted_by = p_actor
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer;
    PERFORM public.record_identity_event('delete', 'reviewer', p_tenant, p_reviewer, p_reviewer, p_actor, p_reason, p_request, p_attestation);
END
$$;

-- restore_reviewer returns a deleted, unhidden reviewer to active (a
-- reviewer has no suspended state).
CREATE FUNCTION public.restore_reviewer(p_tenant text, p_reviewer text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_status text;
    v_hidden_at timestamptz;
    v_tenant_status text;
BEGIN
    SELECT status, hidden_at INTO v_status, v_hidden_at FROM public.reviewers
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'reviewer %L is not registered for tenant %L; nothing was changed. Register them with ''crosscodexd admin reviewer add''',
            left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    -- FOR SHARE keeps delete_tenant from running until this commits.
    SELECT status INTO v_tenant_status FROM public.tenants WHERE tenant_id = p_tenant FOR SHARE;
    IF v_tenant_status = 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'tenant %L is deleted; nothing was changed. To restore its reviewers, restore the tenant first with ''crosscodexd admin tenant restore''',
            left(p_tenant, 64));
    END IF;
    IF v_status <> 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'reviewer %L of tenant %L is not deleted (status %L); nothing was changed',
            left(p_reviewer, 64), left(p_tenant, 64), v_status);
    END IF;
    IF v_hidden_at IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'reviewer %L of tenant %L is hidden; nothing was changed. Run ''crosscodexd admin reviewer unhide'' first',
            left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    UPDATE public.reviewers SET status = 'active', deleted_at = NULL, deleted_by = NULL
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer;
    PERFORM public.record_identity_event('restore', 'reviewer', p_tenant, p_reviewer, p_reviewer, p_actor, p_reason, p_request, p_attestation);
END
$$;

-- hide_reviewer shows a deleted reviewer only by its pseudonym and returns
-- it. The pseudonym is generated as for tenants, kept on unhide, and reused
-- on the next hide.
CREATE FUNCTION public.hide_reviewer(p_tenant text, p_reviewer text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS text
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_status text;
    v_hidden_at timestamptz;
    v_pseudonym text;
BEGIN
    SELECT status, hidden_at INTO v_status, v_hidden_at FROM public.reviewers
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'reviewer %L is not registered for tenant %L; nothing was changed. Register them with ''crosscodexd admin reviewer add''',
            left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    IF v_status <> 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'only a deleted reviewer can be hidden; reviewer %L of tenant %L is %L. Delete them first with ''crosscodexd admin reviewer delete''',
            left(p_reviewer, 64), left(p_tenant, 64), v_status);
    END IF;
    IF v_hidden_at IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'reviewer %L of tenant %L is already hidden; nothing was changed', left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    UPDATE public.reviewers
    SET pseudonym = COALESCE(pseudonym, 'hidden-reviewer-' || left(encode(sha256(uuid_send(gen_random_uuid())), 'hex'), 16)),
        hidden_at = now()
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer
    RETURNING pseudonym INTO v_pseudonym;
    PERFORM public.record_identity_event('hide', 'reviewer', p_tenant, p_reviewer, p_reviewer, p_actor, p_reason, p_request, p_attestation);
    RETURN v_pseudonym;
END
$$;

-- unhide_reviewer shows a hidden reviewer by their ID again; they stay deleted.
CREATE FUNCTION public.unhide_reviewer(p_tenant text, p_reviewer text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_hidden_at timestamptz;
BEGIN
    SELECT hidden_at INTO v_hidden_at FROM public.reviewers
    WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'reviewer %L is not registered for tenant %L; nothing was changed. Register them with ''crosscodexd admin reviewer add''',
            left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    IF v_hidden_at IS NULL THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = format(
            'reviewer %L of tenant %L is not hidden; nothing was changed', left(p_reviewer, 64), left(p_tenant, 64));
    END IF;
    UPDATE public.reviewers SET hidden_at = NULL WHERE tenant_id = p_tenant AND reviewer_id = p_reviewer;
    PERFORM public.record_identity_event('unhide', 'reviewer', p_tenant, p_reviewer, p_reviewer, p_actor, p_reason, p_request, p_attestation);
END
$$;

-- list_reviewers lists a tenant's reviewers; a hidden reviewer is shown
-- only by its pseudonym.
CREATE FUNCTION public.list_reviewers(p_tenant text)
RETURNS TABLE (reviewer_id text, status text, created_at timestamptz, created_by text,
               deleted_at timestamptz, hidden boolean)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT CASE WHEN r.hidden_at IS NULL THEN r.reviewer_id ELSE r.pseudonym END,
           r.status, r.created_at, r.created_by, r.deleted_at, r.hidden_at IS NOT NULL
    FROM public.reviewers r
    WHERE r.tenant_id = p_tenant
    ORDER BY 1
$$;

-- trace_pseudonym maps a tenant or reviewer pseudonym back to the identity
-- and records the lookup, because revealing a hidden identity is itself an
-- audited action. An unknown pseudonym records nothing.
CREATE FUNCTION public.trace_pseudonym(p_pseudonym text, p_actor text, p_reason text, p_request bytea, p_attestation bytea)
RETURNS TABLE (kind text, tenant_id text, identity_id text, status text, hidden boolean)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_kind text;
    v_tenant text;
    v_identity text;
    v_status text;
    v_hidden boolean;
BEGIN
    -- Pseudonyms are unique per table and the prefix names the table, so at
    -- most one row matches.
    SELECT m.kind, m.tenant_id, m.identity_id, m.status, m.hidden
    INTO v_kind, v_tenant, v_identity, v_status, v_hidden
    FROM (SELECT 'tenant'::text AS kind, t.tenant_id, t.tenant_id AS identity_id, t.status,
                 t.hidden_at IS NOT NULL AS hidden
          FROM public.tenants t WHERE t.pseudonym = p_pseudonym
          UNION ALL
          SELECT 'reviewer'::text, r.tenant_id, r.reviewer_id, r.status, r.hidden_at IS NOT NULL
          FROM public.reviewers r WHERE r.pseudonym = p_pseudonym) m;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = format(
            'no tenant or reviewer has pseudonym %L; nothing was recorded. Check the pseudonym in the output that showed it',
            left(p_pseudonym, 64));
    END IF;
    -- p_subject is the pseudonym: a trace request names it, not the identity.
    PERFORM public.record_identity_event('trace', v_kind, v_tenant, v_identity, p_pseudonym, p_actor, p_reason, p_request, p_attestation);
    RETURN QUERY SELECT v_kind, v_tenant, v_identity, v_status, v_hidden;
END
$$;

-- export_identity_events is the one read path for the audit log: no role
-- holds any privilege on identity_events, so 'crosscodexd admin identity
-- export' reads it here before a database is decommissioned. It returns
-- every column, real IDs of hidden tenants and reviewers included, so only
-- tenant_admin (the platform admin) may run it. Pages are keyset-paginated
-- on event_id and bounded, so no call materializes the whole log.
CREATE FUNCTION public.export_identity_events(p_after bigint, p_limit int)
RETURNS TABLE (event_id bigint, occurred_at timestamptz, action text, kind text, tenant_id text,
               identity_id text, actor text, db_user text, reason text, request bytea,
               attestation bytea, attestation_sha256 text)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF p_after IS NULL THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE =
            'the starting event_id is NULL; nothing was read. Pass 0 to start at the first event, or the last event_id already read';
    END IF;
    IF p_limit IS NULL OR p_limit < 1 OR p_limit > 10000 THEN
        RAISE EXCEPTION USING ERRCODE = '22023', MESSAGE = format(
            'page size %s is out of range; nothing was read. Pass a page size from 1 to 10000',
            coalesce(p_limit::text, 'NULL'));
    END IF;
    RETURN QUERY
    SELECT e.event_id, e.occurred_at, e.action, e.kind, e.tenant_id, e.identity_id, e.actor,
           e.db_user, e.reason, e.request, e.attestation, e.attestation_sha256
    FROM public.identity_events e
    WHERE e.event_id > p_after
    ORDER BY e.event_id
    LIMIT p_limit;
END
$$;

REVOKE ALL ON FUNCTION public.export_identity_events(bigint, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.export_identity_events(bigint, int) TO tenant_admin;

REVOKE ALL ON FUNCTION public.add_reviewer(text, text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.delete_reviewer(text, text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.restore_reviewer(text, text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.hide_reviewer(text, text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.unhide_reviewer(text, text, text, text, bytea, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.list_reviewers(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.trace_pseudonym(text, text, text, bytea, bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.add_reviewer(text, text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.delete_reviewer(text, text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.restore_reviewer(text, text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.hide_reviewer(text, text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.unhide_reviewer(text, text, text, text, bytea, bytea) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.list_reviewers(text) TO tenant_admin;
GRANT EXECUTE ON FUNCTION public.trace_pseudonym(text, text, text, bytea, bytea) TO tenant_admin;

-- list_retention_tenants lists every tenant for 'crosscodexd admin retention
-- scan --all-tenants': a deleted tenant's job data still follows retention.
-- tenant_id is real, to scope the scan; display_id is the pseudonym of a
-- hidden tenant, else the tenant_id, and is the only column to print. The
-- caller already holds tenant_admin, which can run delete_tenant and
-- trace_pseudonym, so exposing real IDs here widens nothing.
CREATE FUNCTION public.list_retention_tenants()
RETURNS TABLE (tenant_id text, display_id text, status text)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT t.tenant_id,
           CASE WHEN t.hidden_at IS NULL THEN t.tenant_id ELSE t.pseudonym END,
           t.status
    FROM public.tenants t
    ORDER BY 1
$$;
REVOKE ALL ON FUNCTION public.list_retention_tenants() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.list_retention_tenants() TO tenant_admin;

-- ============================================================================
-- Restricted-role access
-- ============================================================================
-- The daemon runs as app_user (under row-level security), not as the schema
-- owner. These are the definer functions and grants that requires.

-- The daemon checks at startup that the schema is at the migration version
-- it was built for (pkg/db.CheckSchemaVersion). Migrations themselves run as
-- the owner (crosscodexd migrate).
GRANT SELECT ON schema_migrations TO app_user;

-- tenant_is_active lets the gateway (app_user) check one tenant without
-- app.current_tenant, under which the tenants RLS policy hides every row.
-- An unknown tenant is not active.
CREATE FUNCTION public.tenant_is_active(p_id text)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT EXISTS (
        SELECT 1 FROM public.tenants t WHERE t.tenant_id = p_id AND t.status = 'active'
    )
$$;
REVOKE ALL ON FUNCTION public.tenant_is_active(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.tenant_is_active(text) TO app_user;

-- enter_tenant scopes the transaction to p_id for RLS, refusing a deleted
-- tenant (fail closed). Every app_user and graph_user path uses it instead
-- of set_config('app.current_tenant', ...); retention keeps set_config
-- because job data of a deleted tenant still follows retention. An unknown
-- tenant is entered: RLS then matches zero rows. set_config is transaction-
-- local and is not reset on return, because only search_path is a SET clause.
--
-- The check takes no lock, like suspension: a transaction that entered
-- before delete_tenant committed may finish; every later one is refused.
CREATE FUNCTION public.enter_tenant(p_id text)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.tenants WHERE tenant_id = p_id AND status = 'deleted') THEN
        RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = format(
            'tenant %L is deleted; its data is kept but cannot be used. To use it again an operator runs ''crosscodexd admin tenant restore --tenant %s --by <operator> --reason <text>''',
            left(p_id, 64), left(p_id, 64));
    END IF;
    PERFORM set_config('app.current_tenant', p_id, true);
END
$$;
REVOKE ALL ON FUNCTION public.enter_tenant(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.enter_tenant(text) TO app_user, graph_user;

-- require_active_reviewer locks the current tenant's reviewer row FOR SHARE
-- until the caller's transaction ends, so delete_reviewer cannot run while a
-- verdict by that reviewer is being recorded. It is a definer function
-- because FOR SHARE needs UPDATE privilege, which app_user must not have.
--
-- The tenant comes from app.current_tenant, which app_user can set directly
-- with set_config, so this function trusts it exactly as RLS does: it
-- reveals no more than app_user can already SELECT from reviewers. Residual
-- risk: app_user can take FOR SHARE on another tenant's reviewer row and
-- delay that tenant's delete_reviewer until its own transaction ends. It
-- re-checks that the tenant is not deleted, because a direct set_config
-- skips enter_tenant's check. The reviewer messages stay terse: pkg callers
-- map the SQLSTATE (P0002 unregistered, 55000 deleted) to actionable errors.
CREATE FUNCTION public.require_active_reviewer(p_reviewer text)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_tenant text := current_setting('app.current_tenant', true);
    v_status text;
BEGIN
    IF v_tenant IS NULL OR v_tenant = '' THEN
        RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE =
            'require_active_reviewer needs a tenant transaction: call enter_tenant first';
    END IF;
    IF EXISTS (SELECT 1 FROM public.tenants t WHERE t.tenant_id = v_tenant AND t.status = 'deleted') THEN
        RAISE EXCEPTION USING ERRCODE = '42501', MESSAGE = format(
            'tenant %L is deleted; its data is kept but cannot be used. To use it again an operator runs ''crosscodexd admin tenant restore --tenant %s --by <operator> --reason <text>''',
            left(v_tenant, 64), left(v_tenant, 64));
    END IF;
    SELECT r.status INTO v_status FROM public.reviewers r
    WHERE r.tenant_id = v_tenant AND r.reviewer_id = p_reviewer FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = 'P0002', MESSAGE = 'reviewer not registered';
    END IF;
    IF v_status = 'deleted' THEN
        RAISE EXCEPTION USING ERRCODE = '55000', MESSAGE = 'reviewer deleted';
    END IF;
END
$$;
REVOKE ALL ON FUNCTION public.require_active_reviewer(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.require_active_reviewer(text) TO app_user;

-- resumable_jobs lists every live tenant's running jobs. It is the one
-- sanctioned cross-tenant read: at startup crosscodexd resumes running jobs
-- before any tenant is entered, and as app_user RLS on jobs matches zero rows
-- outside a tenant. It returns only running jobs, and none of a deleted
-- tenant (fail closed: enter_tenant would refuse to resume them anyway).
CREATE FUNCTION public.resumable_jobs()
RETURNS TABLE (
    job_id        text,
    tenant_id     text,
    status        text,
    config        jsonb,
    created_by    text,
    created_at    timestamptz,
    updated_at    timestamptz,
    error_message text,
    error_class   text
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT j.job_id, j.tenant_id, j.status, j.config, j.created_by,
           j.created_at, j.updated_at, j.error_message, j.error_class
    FROM public.jobs j
    JOIN public.tenants t ON t.tenant_id = j.tenant_id
    WHERE j.status = 'running' AND t.status <> 'deleted'
    ORDER BY j.created_at
$$;
REVOKE ALL ON FUNCTION public.resumable_jobs() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.resumable_jobs() TO app_user;

-- ============================================================================
-- Apache AGE graph lifecycle
-- ============================================================================
-- Each tenant gets a dedicated named graph (crosscodex_{tenant_id}).
-- This is the graph layer's equivalent of RLS — isolation by namespace
-- rather than by row policy, because AGE manages its own internal tables
-- that RLS cannot reach. Tenants are never hard-deleted, so graphs are
-- created with their tenant and never dropped.
--
-- This section comes last because SET LOCAL search_path below lasts until
-- the end of the migration's transaction.

-- LOAD is safe here because migrations run as the postgres superuser.
-- Application code must NOT use LOAD — see pkg/graphdb/client.go for why.
LOAD 'age';
SET LOCAL search_path = ag_catalog, "$user", public;

CREATE OR REPLACE FUNCTION public.tenant_graph_name()
RETURNS TEXT AS $$
    SELECT 'crosscodex_' || current_setting('app.current_tenant');
$$ LANGUAGE sql STABLE;

CREATE OR REPLACE FUNCTION public.assert_tenant_graph(graph_name TEXT)
RETURNS VOID AS $$
BEGIN
    IF graph_name != 'crosscodex_' || current_setting('app.current_tenant') THEN
        RAISE EXCEPTION 'graph "%" does not match current tenant context (expected "crosscodex_%")',
            graph_name, current_setting('app.current_tenant')
            USING ERRCODE = 'insufficient_privilege';
    END IF;
END;
$$ LANGUAGE plpgsql;

-- Automatically create a graph when a tenant is provisioned.
-- Ownership transfer is critical: this trigger runs as the postgres
-- superuser, so ag_catalog.create_graph() creates the schema owned by
-- postgres. graph_user needs to own the schema and all objects inside it
-- because AGE cypher commands internally perform DDL.
--
-- schema_name is typed `name`, not TEXT, on purpose. PostgreSQL truncates
-- identifiers to 63 bytes (NAMEDATALEN-1); for a tenant_id where
-- 'crosscodex_' || tenant_id exceeds 63 bytes the schema and its AGE label
-- tables are created under the truncated name. Declaring schema_name as
-- `name` applies the same truncation to the variable, so create_graph(), the
-- ALTER SCHEMA, and both object loops all reference the identical actual
-- schema name. With TEXT the loops compared pg_tables.schemaname (truncated)
-- against the untruncated variable, never matched, and left _ag_label_vertex
-- / _ag_label_edge owned by postgres — graph_user then hit "permission
-- denied for table _ag_label_vertex" on the first cypher call.
CREATE OR REPLACE FUNCTION public.create_tenant_graph()
RETURNS TRIGGER AS $$
DECLARE
    schema_name name := 'crosscodex_' || NEW.tenant_id;
    tbl RECORD;
    seq RECORD;
BEGIN
    PERFORM ag_catalog.create_graph(schema_name);
    EXECUTE format('ALTER SCHEMA %I OWNER TO graph_user', schema_name);
    FOR tbl IN SELECT tablename FROM pg_tables WHERE schemaname = schema_name LOOP
        EXECUTE format('ALTER TABLE %I.%I OWNER TO graph_user', schema_name, tbl.tablename);
    END LOOP;
    FOR seq IN SELECT sequencename FROM pg_sequences WHERE schemaname = schema_name LOOP
        EXECUTE format('ALTER SEQUENCE %I.%I OWNER TO graph_user', schema_name, seq.sequencename);
    END LOOP;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER tenant_graph_create
    AFTER INSERT ON tenants
    FOR EACH ROW EXECUTE FUNCTION public.create_tenant_graph();

GRANT EXECUTE ON FUNCTION public.tenant_graph_name() TO graph_user;
GRANT EXECUTE ON FUNCTION public.assert_tenant_graph(TEXT) TO graph_user;

GRANT USAGE ON SCHEMA ag_catalog TO graph_user;
GRANT SELECT ON ALL TABLES IN SCHEMA ag_catalog TO graph_user;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ag_catalog TO graph_user;
