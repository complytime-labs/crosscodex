# Data Retention Lifecycle

This document describes how the retention engine works: its pipeline, the
role-based purge carve-out, the archive-before-purge guarantee, the API-first
design, and the tenant-isolation model. For operator/user instructions (CLI,
config, cron) see [Data Retention and Legal Holds](../retention-and-legal-holds.md).

## Overview

The retention engine enforces per-data-class lifecycle policy: expired data is
archived to a secondary store and then purged from the primary store, unless a
legal hold covers it. A scan is always scoped to exactly one tenant.

Lifecycle enforcement is an API-first, per-tenant operation, not a batch cron
script that reaches directly into the database: a scan runs with the caller's
tenant in its context, so row-level security confines it to that tenant and the
legal-hold check runs before anything is purged (see [Tenant Isolation
Model](#tenant-isolation-model)).

## Engine Pipeline

`retention.Engine.Scan(ctx, ScanOptions) (Report, error)` runs a five-stage
pipeline (`pkg/retention/engine.go`). The context MUST already carry the target
tenant (`tenant.WithTenant`); every database path is RLS-scoped and an unscoped
context default-denies.

1. **HoldStore.Active** — load the tenant's active holds (plus global holds; see
   Tenant Isolation below) as of `ScanOptions.Now`.
2. **Collector** — enumerate candidates. `NewDBCollector` reads completed jobs
   and `NewCatalogCollector` reads catalogs, both from relational tables inside a
   tenant transaction; `NewObjectCollector` lists objects under a class prefix in
   the primary object store (attestations). A candidate is emitted only if
   `Policy.Expired(class, tenant, createdAt, now)` is true. The last two also
   record which jobs a candidate belongs to (`Candidate.JobIDs`): the job in an
   attestation's key, or every job whose stored config names the catalog. An
   object that names no job, such as `attestation/ingest/...`, is marked
   `UnknownJob`. The catalog collector drops the user from its context, because
   the `jobs` policy would hide other users' jobs and so the holds on them.
3. **HoldChecker** — drop any candidate covered by an active hold
   (`Hold.Covers`). A hold on a job covers the job, any candidate that lists it
   in `JobIDs`, and every `UnknownJob` candidate (fail closed). Held candidates
   are counted in `Report.Held` and never archived or purged.
4. **Archiver** — copy the candidate to the archive store, then read it back and
   compare content hashes (see Archive-Verify Guarantee). On any archive error
   the engine appends to `Report.Errors`, **skips the purge for that candidate**,
   and continues with the next one.
5. **Purger** — delete the candidate from the primary store (see Role-Based
   Purge Carve-Out).

Each successful archive/purge emits an audit record
(`ActionArchive`/`ActionPurge`) via the `AuditPublisher`. Audit-publish failures
are non-fatal and recorded in `Report.Errors`. `ScanOptions.DryRun` runs stages
1–3 and reports what would be archived/purged without mutating anything.

`Report` carries aggregate counters (`Scanned`, `Held`, `Archived`, `Purged`), a
`PerClass` breakdown, and the accumulated non-fatal `Errors`.

### Purgeable classes (audit carve-out)

The engine collects and purges three classes directly: `JobResults` (completed
jobs, relational), `Catalogs` (relational), and `Attestation` (objects);
`tierField` in `pkg/retention/tier.go` maps each to its configured tier. A
`Catalogs` candidate is purged as an aggregate together with its relational
dependents — `classifications`, `controls`, `catalog_containers`, and `embeddings`. `Embeddings` is
therefore **not** collected independently: the table carries no per-row timestamp
(no `created_at` column), so `retention.tiers.embeddings` cannot drive an
independent scan and embedding lifetime is bound to the parent catalog's
retention. (Adding a `created_at` to `embeddings` for independent embedding
retention is a noted follow-up, mirroring the audit-class note below.) The
audit classes — decisions, LLM, and events — are deliberately **not**
engine-purged: `tierField` returns the empty tier for them, which
`Policy.Expired` treats as indefinite. Audit retention is instead enforced by
JetStream stream `MaxAge`, configured under `nats.streams.audit_llm_retention`
and `nats.streams.audit_events_retention` (see
[Audit Streams](audit-streams.md)). Any `retention.defaults.audit_*` tier in
config is accepted for completeness but never drives an engine purge.

## Archive-Verify Guarantee

Purge never runs on data that was not provably archived first. The archiver
(`pkg/retention/archive.go`):

- For object candidates: `Get` from primary, `Put` to archive, then `Get` the
  archived copy back and compare `storage.ContentHash` of source and read-back.
  The two stores must be separate, or the read-back compares an object with
  itself: `pkg/config` (`validateArchiveStore`) refuses an archive that overlaps
  `storage.objects`. It compares configured names only, so it does not see a
  symlink, a bind mount or an S3 access point that leads to the same place.
- For relational candidates: serialize to JSON inside a tenant transaction, `Put`
  it to the archive at the deterministic key `db/<class>/<id>.json`, read it back,
  and compare hashes. Every relational class is an **aggregate** — a parent row
  plus its FK-child sets — built by one
  `json_build_object(... json_agg(row_to_json(...)) ...)` query (child sets
  ordered deterministically so an unchanged parent re-archives byte-stably, each
  `COALESCE`d to `[]`):
  - `JobResults`: the completed job plus rows in the four tables that
    `REFERENCES jobs(job_id)` — `job_stages`, `vote_summaries`,
    `analysis_results`, `relationship_candidates` — and `requires_candidates`,
    which is job-scoped data associated by its `job_id` **column** (no FK) rather
    than a true FK child. It also archives the job's result-cache audit record
    (`job_cache_entries`, `job_cache_stats`; append-only, pinned by the job's
    attestation) and purges the results the job stored for reuse
    (`llm_result_cache` rows whose `job_id` is the job), which are never
    archived.
  - `Catalogs`: the catalog plus its `classifications`, `controls` and `containers` (the
    `catalog_containers` rows, archive key `containers`). The archive
    doc deliberately **omits `embeddings`** even though the purge deletes them:
    embeddings are derived/regenerable, so they are purge-only. This
    archive⊆purge asymmetry is intentional — do not add embeddings to the archive
    to "match" the purge. The purge also deletes cached LLM results whose
    request carried the catalog's text (`llm_result_cache.source_catalog_id` or
    `target_catalog_id`), purge-only like embeddings.

  If the parent row is absent its field is `NULL` (`row_to_json` over no rows) and
  the archiver errors rather than writing an empty document; the guarded parent
  key is per class (`job` for jobs, `catalog` for catalogs). The archive query and
  the purge delete plan are a matched pair (`dbAggregateQueries` in `archive.go`,
  `dbAggregates` in `purge.go`) so — modulo the deliberate embeddings and
  `llm_result_cache` omissions — the archived set and the deleted set cannot
  drift.

  The `requires_candidates` / `requires_votes` / `requires_consensus` tables carry
  a `job_id` **column** but have no foreign key to `jobs`, so they never block the
  job delete. `requires_candidates` is the only one written in production
  (`internal/pipeline/candidate_writer.go`), so it **is** folded into the
  `JobResults` aggregate above — archived and purged with its job. `requires_votes`
  and `requires_consensus` have no production writer, so purging them would be
  dead work; they are intentionally left out (revisit if a writer is added).

If the hashes differ the archiver returns `ErrArchiveVerify`; the engine records
the error and leaves the primary copy in place. A silently corrupting archive
backend therefore results in retained primary data and a recorded error — never
data loss. This is covered end-to-end by the corrupting-backend spec in
`pkg/retention/engine_integration_bdd_test.go`.

## Role-Based Purge Carve-Out

Primary data is protected by delete-path immutability triggers: the ordinary
`app_user` role cannot delete completed jobs or other terminal records. Purge is
therefore performed under a dedicated, sanctioned credential:

- The initial schema creates a `NOLOGIN` group role `retention_purge` and a
  `purge_user` login role that is a member of it. `purge_user` is **not**
  `BYPASSRLS`; it is still subject to tenant isolation. It is the only credential
  the delete-path immutability triggers accept.
- The `Purger` (`pkg/retention/purge.go`) MUST be constructed with a connection
  authenticated as `purge_user`. It sets `app.current_tenant` per candidate and
  deletes within a tenant transaction, so RLS still confines it to one tenant.
- Every purgeable relational class is an aggregate; the purge deletes the FK
  children **before** the parent, in one transaction:
  - `JobResults`: `DELETE FROM <child> WHERE job_id = $1` for each of `job_stages`,
    `vote_summaries`, `analysis_results`, `relationship_candidates`, and
    `requires_candidates` (job-scoped by column, no FK), then
    `DELETE FROM jobs WHERE job_id = $1`.
  - `Catalogs`: first the catalog is taken out of its document's version chain
    (see below), then `DELETE FROM <child> WHERE catalog_id = $1` for each of
    `classifications`, `embeddings`, `controls`, `catalog_containers`, then
    `DELETE FROM catalogs WHERE catalog_id = $1`. Note `embeddings` is deleted here
    though it is absent from the archive doc (purge-only; see Archive-Verify).

  The children reference only the parent (not one another), so their relative order
  is free; the parent MUST be last, or the FK (which has no `ON DELETE CASCADE`)
  raises `foreign_key_violation`. All table/column names are compile-time
  constants; the candidate id is only ever a bound `$1`. The initial schema
  grants `purge_user` `SELECT` and `DELETE` on every table above. `jobs`,
  `job_stages`, `vote_summaries` and `classifications` have immutability delete
  triggers, which accept `purge_user` through its `retention_purge` membership;
  the other tables have none, so the grant alone suffices.
- **Version lineage.** The lineage foreign keys
  (`catalogs.supersedes_catalog_id` and `catalog_documents.current_catalog_id`)
  are `ON DELETE NO ACTION`, so a catalog that another version supersedes, or
  that is a document's current version, cannot simply be deleted. Before the
  deletes, the purge reads `catalog_documents`: a document's current version is
  refused with `ErrCatalogIsCurrent` (the error names the document and says to
  import a newer version first) and nothing is deleted. Otherwise the version
  that supersedes the catalog is re-pointed to the catalog's own predecessor
  (NULL for a first version), which keeps the chain intact. A scheduled scan
  never reaches that refusal for a version that was current when it was
  collected: `catalogCollector` joins `catalog_documents` (app_user's `SELECT`
  grant) and returns an expired current version with
  `Candidate.Protected` set, which `Engine.Scan` skips like a held candidate
  (counted in `held`; no archive, purge, audit record or error). It purges an
  expired superseded version. The purge refusal remains as defence in depth
  for a version that became current after collection. The baseline
  grants `purge_user` exactly what this needs: `SELECT` on
  `catalog_documents` and `UPDATE (supersedes_catalog_id)` on `catalogs`.
- `Purge` handles one candidate per transaction. `PurgeBatch` deletes several
  relational candidates of one tenant in a single transaction, all or none; it
  refuses an empty batch, mixed tenants and object candidates before it begins.
- The daemon opens this connection from `config.Database.PurgeDSN`
  (`cmd/crosscodexd/bootstrap.go`). When `PurgeDSN` is unset the Purger falls
  back to the app pool so scans still run, but purges fail closed against the
  immutability triggers rather than silently deleting under the wrong role.

## Retiring a Catalog Version

`CatalogService.RetireCatalogVersion` (CLI: `crosscodex catalog retire
<slug>@<label>...`) deletes chosen versions of a catalog document on request.
Retention never retires anything implicitly. The CLI refuses without `--yes`
and lists the versions it would retire; the RPC has no preview or confirmation
of its own. There is no restore path: nothing in `pkg/retention` or the CLI
reads an archived catalog back or re-imports it, so the archive copy
(`db/catalogs/<id>.json` plus its controls and containers, see
[Archive-Verify Guarantee](#archive-verify-guarantee)) is the only copy and
recovery is manual. `internal/catalog/retire.go`
implements it on the retention engine's own parts:

1. **Resolve every label first.** The labels are looked up among the
   document's versions. An unknown document or label is `NotFound`, and a
   label that two versions share is refused. Nothing has been changed at this
   point.
2. **Check every protection for every version.** A version is protected, and
   the whole request is refused with `ErrVersionProtected`
   (`FailedPrecondition`), when any of these holds:
   - it is the document's current version (`ErrVersionIsCurrent`, which wraps
     `ErrVersionProtected`);
   - an active hold covers it as a `ClassCatalogs` candidate (`Hold.Covers`,
     the check `HoldChecker` applies);
   - an active hold names a job (`HoldScope.JobID`) whose stored config
     references it (`jobconfig.ExtractCatalogs`);
   - a job whose stored config references it is not finished: its
     `jobs.status` is not `completed`, `failed` or `cancelled` (an unknown
     status counts as unfinished). The message says to wait for the job or
     cancel it with `crosscodex run cancel`;
   - a job whose stored config references it has attestation objects under
     `attestation/<job_id>/`. The catalog's own ingest attestation
     (`attestation/ingest/...`) does not count: it records the import, not a
     result that depends on the version;
   - a job's stored config is NULL or cannot be read, since it might
     reference the version.

   The error lists every blocker it found, with what to do about each. It
   names only the caller's tenant's holds, jobs and documents.
3. **Archive, then purge.** Each version is archived with the `Archiver` and
   verified, then all of them are deleted with one `PurgeBatch` call: one
   `purge_user` transaction that re-points the lineage and deletes the
   aggregates. A failed archive deletes nothing. Each version gets an `archive`
   and a `purge` audit record (actor `catalog-retire`).

Retire leaves graph `Control` and `Container` nodes in place. The graph is a
materialized view of the relational tables (see AGENTS.md), and the retention
purge does not touch it either.

Retire needs the `purge_user` connection and an archive backend, so only the
`all` and `gateway` roles offer it, and only when `database.purge_dsn` is set
(wiring: [service-runtime.md](service-runtime.md)). Elsewhere, including a
`gateway` role without `database.purge_dsn`, it fails closed with
`FailedPrecondition` and says so. Cost: one read of the document's versions,
one read of the tenant's job configs, one object listing per job that
references a version, then the archive and the purge. No LLM calls are made.

## Tenant Isolation Model

Retention is per-tenant end to end; RLS is the enforcement boundary, not
application code.

- **Per-request, per-tenant engine.** A fresh engine is built for a single
  resolved tenant per request (`engineFor`), and the scan context is scoped with
  `tenant.WithTenant` before `Engine.Scan`. `DBCollector`, `archiveDB`, and
  `purgeDB` all begin tenant transactions that set `app.current_tenant`; an
  unscoped context is rejected with `ErrTenantRequired`.
- **`retention_holds` RLS.** The `tenant_isolation` policy lets a
  tenant see its own holds **and** global holds (`tenant_id IS NULL`), so a
  global hold blocks every tenant's purge — this mirrors the wildcard semantics
  of `HoldScope` in `pkg/retention/hold.go`. The `WITH CHECK` clause is stricter:
  `app_user` may only write rows for the current tenant and may **not** create
  global (NULL-tenant) holds. Global holds are a privileged-path concept, never
  created through the tenant-scoped admin API.
- **Hold names are unique per tenant.** Two partial unique indexes on active
  holds (in `001_initial_schema`): `(tenant_id, name)` for
  tenant holds and `(name)` among global holds. A name unique across all
  tenants (as the baseline once had) let a tenant learn from `AlreadyExists` that another
  tenant held that name, and block it. `HoldStore.Release` filters on the
  context tenant, so releasing by name never touches another tenant's hold
  (RLS hides it anyway) or a global hold of the same name (which the `WITH
  CHECK` clause would refuse, failing the whole release); a name only a global
  hold has answers `ErrHoldNotFound`.
- **`CreateHold` forces the scope tenant.** The admin service overwrites the
  incoming scope's tenant with the resolved caller tenant
  (`internal/admin/service.go`), so a caller cannot plant a hold for another
  tenant. This is defense-in-depth atop the RLS `WITH CHECK`.
- **On-host one-shot is unauthenticated by design.** `crosscodexd admin
  retention scan --tenant <id>` (`cmd/crosscodexd/admin.go`) runs in-process on
  the host with no RPC authentication, consistent with the `healthcheck` and
  `version` one-shots. It selects its tenant via `--tenant` and scopes the
  context before scanning; RLS still confines every database operation to that
  tenant. `--all-tenants` lists every tenant, deleted and suspended included, through
  the `tenant_admin` role's `list_retention_tenants()`
  (`cmd/crosscodexd/admin_batch.go`), then scans each one the same way, one at
  a time, on one set of connections opened before the first valid tenant; the
  scan itself never runs as `tenant_admin`. A deleted tenant's job data still
  follows retention, so the retention wiring uses `db.NewRetentionTenantPool`,
  which scopes with `set_config` and skips `enter_tenant`'s deleted-tenant
  refusal. Judgements have no retention grant, so retention cannot touch them.
  A hidden tenant is printed by its pseudonym, but retention audit records and
  NATS subjects carry the real tenant ID even for hidden tenants: hiding is
  view-level. Holds for deleted tenants are guarded only by the gateway's
  `tenant_is_active` check.

The cross-tenant isolation spec in
`pkg/retention/engine_integration_bdd_test.go` proves this end to end against a
live database: expired data seeded under tenant A is untouched by a scan scoped
to tenant B.

## Tests

- Unit specs: `pkg/retention/*_bdd_test.go` (collectors, policy, hold matching,
  archiver, purger, engine wiring with fakes).
- Integration specs (`//go:build integration`, real PostgreSQL + on-disk
  stores): `pkg/retention/engine_integration_bdd_test.go` and
  `pkg/retention/hold_store_integration_bdd_test.go`. Run with
  `task test:integration:db` (see [podman-dev-container.md](podman-dev-container.md) for the
  `TMPDIR`/`STORAGE_DRIVER` setup under local podman).
