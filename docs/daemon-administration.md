# Daemon Administration

On-host commands of `crosscodexd`: schema migration, retention scans, artifact reconciliation and adjudication, backups, tenants and identities, and how to schedule them. They run on the host the daemon runs on and are not served over the network.

## Database Migration (`crosscodexd migrate`)

`crosscodexd` never migrates. Before the first start, and after every upgrade, run:

```sh
crosscodexd migrate
```

It connects as the schema owner (`database.migration_dsn`, env `CROSSCODEX_DATABASE_MIGRATION_DSN`), applies pending migrations, sets the passwords of `app_user`, `graph_user`, `purge_user`, `tenant_admin` and `backup_user` from the passwords in `database.dsn`, `database.graph_dsn`, `database.purge_dsn`, `database.tenant_admin_dsn` and `backup.dsn`, and provisions `tenants.default_tenant`. It is idempotent. It refuses, changing nothing, a database an earlier pre-release build migrated past the current baseline (see the [development history](pre-0.0.1-history.md)); recreate that database. The daemon and the `crosscodexd admin` commands that open the application database (`retention scan`, `reconcile artifacts`, and `adjudicate artifacts` including `review`, `show` and `decide`) refuse a superuser, `BYPASSRLS` or table-owner connection, and a schema that is not at the latest migration. `admin tenant`, `admin identity` (`database.tenant_admin_dsn`) and `admin backup` (`backup.dsn`) do not run these checks. See [Database Migrations](dev/migrations.md). The embedded `crosscodex` CLI is unchanged: it migrates and provisions with the DSN it is given.

## Daemon One-Shot (`crosscodexd admin`)

For on-host operation (e.g. an external scheduler running next to the daemon),
`crosscodexd` exposes in-process one-shot commands. Like `healthcheck` and
`version`, they are **unauthenticated by design**. They run locally against the
daemon's configured resources and select their tenant with `--tenant`, or run
for every active tenant with `--all-tenants` (`retention scan --all-tenants`
covers every tenant, deleted and suspended included, because a deleted tenant's
job data still follows retention):

```sh
crosscodexd admin retention scan --tenant acme
crosscodexd admin retention scan --tenant acme --dry-run
crosscodexd admin retention scan --all-tenants

crosscodexd admin reconcile artifacts --tenant acme
crosscodexd admin reconcile artifacts --tenant acme --dry-run --max-edges 10000
crosscodexd admin reconcile artifacts --all-tenants --dry-run

crosscodexd admin adjudicate artifacts --tenant acme
crosscodexd admin adjudicate artifacts --tenant acme --dry-run
crosscodexd admin adjudicate artifacts --tenant acme --reproject
crosscodexd admin adjudicate artifacts --all-tenants --max-pairs 500

crosscodexd admin cleaning --reproject --tenant acme --dry-run

crosscodexd admin adjudicate artifacts review --tenant acme
crosscodexd admin adjudicate artifacts show --tenant acme --pair 3f9c0a1b2d4e5f60
crosscodexd admin adjudicate artifacts decide --tenant acme --pair 3f9c0a1b2d4e5f60 --verdict rejected --reviewer jdoe --expect <token>
```

`retention scan` and an `adjudicate artifacts` run without `--dry-run` or
`--reproject` publish audit events, so they attach to the daemon's NATS server. They refuse to start
when `nats.url` is empty, because embedded mode would start a second JetStream
server on the daemon's store directory. They also refuse a server whose audit
streams do not exist yet, and never create or update a stream, so a one-shot
cannot change the daemon's stream retention. Start the daemon first.

`--all-tenants` and `--tenant` are mutually exclusive, and `adjudicate
artifacts review` and `decide` take `--tenant` only. With `--all-tenants`:

- **Tenant list:** the command lists tenants through
  [`database.tenant_admin_dsn`](#tenant-administration) and skips suspended ones.
  It refuses to run when that DSN is unset.
- **Order and output:** tenants run one at a time in ID order, on one set of
  connections opened for the whole run. Each report on stdout is preceded by a
  `tenant: <id>` line.
- **Failures:** a failing tenant does not stop the rest. Its error goes to
  stderr, and once every tenant has run the command prints
  `<n> of <m> tenants failed: <ids>` and exits `1`. If the command's
  connections or configuration cannot be opened at all (for example the
  database, graph or NATS is unreachable, or the adjudicator's prompts or LLM
  client cannot be set up), the command prints that one error and exits `1`
  without running any tenant.
- **No active tenants** (`retention scan`: no tenants): the command says so on stderr and exits `0`.

`reconcile artifacts` links equivalent artifacts across controls and catalogs:

- **Exact duplicates:** artifacts with the same type and normalized name join one
  `ArtifactGroup` node through `MEMBER_OF` edges.
- **Overlapping names:** groups of one type whose names overlap (token-set overlap of
  0.6 or more) get a scored `SAME_AS` edge.

It never merges or deletes nodes. Every run is a full pass, and re-running it over
an unchanged graph writes no graph elements (it re-queues open pairs for
adjudication, which leaves already-queued pairs unchanged), so it is safe to
schedule (cron, Kubernetes CronJob) once per tenant or once with `--all-tenants`.

- **Overlapping runs:** do not run two reconciles for the same tenant at the same
  time.
- **`--max-edges`:** defaults to 50000. A run that would add more `SAME_AS` edges
  fails before writing anything; this usually means an over-broad artifact name.
- **Exit codes:** 0 on success, 1 on failure, 2 on usage errors.
- **`--dry-run`:** the `new_*` counts report what the run would have written.

`reconcile artifacts` also queues every overlapping-name pair for
adjudication in PostgreSQL (`artifact_pair_verdicts`). It skips pairs that are
closed, meaning confirmed or rejected, and reports them in its `closed` row. It
therefore needs the database as well as the graph.

`adjudicate artifacts` asks an LLM panel whether each queued pair really
denotes one artifact. Token overlap over-matches containment: "Policy" scores
1.0 against "Password Policy".

- **Confirmed:** the panel says yes. The scored edge is superseded by a
  `SAME_AS` edge with `determination_type` `llm_panel`.
- **Rejected:** the panel says no. The scored edge is superseded and nothing
  replaces it.
- **Undecided:** the panel split or fell below
  `analysis.artifact_adjudication.consensus_threshold`. Automation does not
  retry the pair; only a [human verdict](#human-verdicts) can change it.
- **Failed:** too many calls failed or replies did not parse. The pair is
  retried after a backoff (`retry_base_delay`, doubling per failure up to
  `retry_max_delay`; 1 minute and 24 hours by default) and is abandoned after
  `max_attempts` failures.
- **LLM unavailable:** if every call for a pair fails because the LLM gateway
  is unavailable or not configured, the rate limit is hit, the credentials
  cannot be resolved or are rejected, or the model is not allowed, the
  tenant's run stops, the command exits `1`, and the pair is
  not charged a failure. An outage or a wrong key therefore cannot abandon the
  queue; fix the cause and run the command again. With `--all-tenants`, an
  outage stops each tenant's run in turn: every tenant fails fast on its first
  pair, no attempts are charged, and the command exits `1` naming them.
- **Human verdicts win:** automation never overwrites a pair a human decided
  with `decide` (see [Human verdicts](#human-verdicts)). If one lands while
  the panel is running, the panel's opinion is stored as dissent and the
  graph keeps the human verdict.

Other behavior:

- **Scheduling:** run `reconcile artifacts` first, then `adjudicate
  artifacts`, each on its own schedule. Concurrent adjudicators are safe:
  each pair is leased to one run at a time, and a pair whose lease expired
  before its panel started is skipped and retried by a later run.
- **`--max-pairs`:** the most pairs sent to the panel per tenant per run
  (default 200), which bounds LLM spend. Every pair costs
  `len(models) × samples_per_model` completions.
- **Report:** `reset` (with `--reproject`: verdicts marked for
  re-projection), `recovered` (verdicts from earlier runs written to the graph
  now), `orphaned` (confirmations whose groups are gone from the graph),
  `leased`, `confirmed`, `rejected`, `undecided`, `failed`, `abandoned`,
  `dissent` (a human decided the pair meanwhile), `stale` (another run decided
  it meanwhile), `expired` (lease expired before the panel started), `fenced`
  (a newer verdict replaced the one being written to the graph, or another
  run took over the write; the newer verdict is written next) and `busy`
  (another run is writing the pair's verdict to the graph and finishes it).
- **Audit:** every panel call publishes an LLM audit event to the
  `AUDIT_LLM` stream (see [Audit Trails](../README.md#audit-trails)), so a real run also
  attaches to the daemon's NATS server (see above). A tenant run's events
  share the job ID
  `artifact-adjudication-<uuid>`, logged as `run.id`.
- **`--dry-run`:** reports `pending`, `due` and `unprojected` counts without
  leasing, calling the LLM or writing verdicts or graph elements. It opens no
  LLM client and no NATS connection, so it runs on a host without an LLM
  gateway or NATS (the configuration check below still applies). Like every
  command that opens the database, it does not migrate: it refuses an
  outdated schema and points at `crosscodexd migrate`.
- **`--reproject`:** with `--tenant` only. Marks the tenant's projected
  confirmed and rejected verdicts, LLM-panel and human alike, unprojected and
  writes them back to the graph (`reset` counts them), then stops: it leases
  no pairs and makes no LLM calls, so like `--dry-run` it needs no LLM
  gateway or NATS. Use it after rebuilding the tenant's graph, then run
  without `--reproject` to adjudicate due pairs. It cannot be combined with
  `--dry-run`, `--max-pairs` or `--all-tenants`.
- **Configuration:** the command refuses to run until
  `analysis.artifact_adjudication.enabled` is `true` and `models` is set (see
  [Key Configuration Examples](../README.md#key-configuration-examples)). `review` and
  `decide` do not.
- **Prompt:** the panel uses the `artifact_same_as` prompt. Like any other
  prompt, a YAML file with that `name` in `$XDG_DATA_HOME/crosscodex/prompts/`
  or in a directory listed in `prompt.layer_paths` overrides it. Artifact
  names and samples come from analyzed catalogs, so they are flattened to one
  line, stripped of invisible characters, capped and escaped before they reach
  the prompt.
- **Exit codes:** 0 on success, 1 on failure, 2 on usage errors.
- **Clocks:** leases, and the claims that reserve a verdict while it is
  written to the graph, are timed by the clock of the host running the
  command (`adjudicate` or `decide`). Keep every such host in sync (NTP);
  otherwise a skewed host can take a pair whose lease or claim has not yet
  expired. A host whose clock runs far ahead holds its claims that far into
  the future: until then every run skips the pair (`--dry-run` still counts
  it as `unprojected`) and its verdict does not reach the graph.
  `--reproject` does not clear a claim; clearing one early takes a manual
  database update of that pair's row.

After rebuilding a tenant's graph, re-run the reconciler, then run
`crosscodexd admin adjudicate artifacts --tenant <tenant> --reproject` to write
the tenant's verdicts back to the graph, human verdicts included.

`crosscodexd admin backup` captures, lists, verifies and restores PostgreSQL (WAL-G base backups plus WAL archiving for PITR), tenant object stores, and the JetStream audit streams:

```sh
crosscodexd admin backup run
crosscodexd admin backup list
crosscodexd admin backup verify [--point ID]
crosscodexd admin backup restore --point ID
```

- `backup run` — captures Postgres, every tenant's objects and the audit streams into a new backup point.
- `backup list` — lists complete backup points (and incomplete ones separately).
- `backup verify` — checks blob/snapshot checksums, WAL-G base backup presence, WAL continuity and staleness.
- `backup restore` — restores objects and audit streams from a backup point; Postgres is restored separately with `crosscodex-db-restore`.

Exit codes: 0 ok, 1 failure or stale, 2 usage error. See [deploy/README.md, Backups](../deploy/README.md#backups) for setup, the run/verify/restore procedures, and PITR.

### Human verdicts

`adjudicate artifacts review`, `show` and `decide` let a person settle the
`SAME_AS` pairs the panel could not, or overrule a panel verdict. The workflow
has three steps: list, read, decide.

```sh
crosscodexd admin adjudicate artifacts review --tenant acme --limit 20
crosscodexd admin adjudicate artifacts show --tenant acme --pair 3f9c0a1b2d4e5f60
crosscodexd admin adjudicate artifacts decide --tenant acme --pair 3f9c0a1b2d4e5f60 --verdict confirmed --reviewer jdoe --expect <token>
```

**1. `review`** lists up to `--limit` pairs (default 100), oldest first, that
need a person:

- `undecided` and `abandoned` pairs;
- human verdicts that a later panel run disagreed with (its opinion is stored
  as dissent).

Its columns are `PAIR` (the pair ref), `STATUS`, `BY` (who decided it:
`llm_panel`, `human`, or `token_overlap` for an abandoned pair), `VOTES`,
`TYPE`, `LOW` and `HIGH` (the two artifact groups' names), `SCORE` (token
overlap) and `DISSENT` (the dissenting verdict, or `-`). `VOTES` is the
current panel verdict's split:

- `2/3 same`: two of three valid votes said the groups are the same;
- `2/3 same (1 failed)`: the same, with one more vote that failed and did not
  count;
- `unreadable`: the stored votes cannot be decoded; `show` prints the error;
- `-`: no panel verdict (an abandoned or human-decided pair).

Names come from analyzed catalogs, so they are flattened to one line,
stripped of control and invisible characters and capped before they are
printed. With nothing to review it prints `no pairs need review`.

**2. `show`** prints everything a reviewer needs to decide one pair, so the
decision rests on the panel's reasoning and not only its vote count:

```text
PAIR        3f9c0a1b2d4e5f60
TYPE        policy
LOW         Access Control Policy
HIGH        Access Policy
SCORE       0.71
STATUS      undecided
BY          llm_panel / artifact-adjudicator
CONFIDENCE  0.50
DECIDED     2026-10-13T09:14:02.51Z
PROMPT      artifact_same_as v1.1.0

VOTES (1 same, 1 distinct, 1 failed; 2 valid of 3)
  voter-a  same  high
    Both titles name the organization's access control policy ...
  voter-b  distinct  medium
    The second document scopes only remote access ...
  voter-c  failed  -

PANEL DISSENT
  none

RELATED PAIRS (showing 1 of 1 that share a group)
  7d21e0c4b9a85f36  confirmed  llm_panel  Access Policy | Access Control Standard

EXPECT    9be41c07d3a2f685
To decide: crosscodexd admin adjudicate artifacts decide --tenant acme --pair 3f9c0a1b2d4e5f60 --verdict <confirmed|rejected> --reviewer <id> --expect 9be41c07d3a2f685
```

The example is illustrative; values vary. Its sections:

- **Header:** the pair, its artifact groups, the token-overlap `SCORE`, the
  current `STATUS`, who decided it (`BY` is determination type / decider),
  `CONFIDENCE`, `DECIDED` time and the prompt that produced the panel verdict.
- **`VOTES`:** the split, then each vote's voter, decision (`same`,
  `distinct` or `failed`), confidence and justification.
- **`PANEL DISSENT`:** on a human verdict, the panel's opinion, labelled
  `overridden by the human verdict` (the panel verdict the person replaced),
  `given after the human verdict (disputed)` (a later panel run disagreed;
  the pair is in `review`) or `given after the human verdict (agrees)`. A
  dissent that cannot be decoded is labelled `unreadable`. Otherwise `none`.
- **`LAST ERROR`:** shown only when the last panel attempt failed.
- **`RELATED PAIRS`:** other pairs that share a group with this one, with
  their status and decider. `--related <n>` sets how many to list (default
  20, must be positive); the heading says how many exist in total.
- **`EXPECT`:** the token `decide` needs, and a ready-to-edit `decide`
  command.

Everything printed from stored data is cleaned the same way as `review`.
`show` changes nothing. If the stored votes cannot be decoded, it prints the
pair with an `unreadable` `VOTES` section and the `EXPECT` token anyway, then
exits 1 with the error; the pair can still be decided.

**3. `decide`** records the verdict, using the `EXPECT` token from `show`
(see the `--expect` item below).

To change a verdict the panel already reached, find the pair with `--name`:

```sh
crosscodexd admin adjudicate artifacts review --tenant acme --name "access policy"
crosscodexd admin adjudicate artifacts decide --tenant acme --pair 7d21e0c4b9a85f36 --verdict rejected --reviewer jdoe --expect <token>
```

`review --name <text>` lists, instead of the review queue, up to `--limit`
pairs in any status (pending, confirmed, rejected, undecided, abandoned),
whoever decided them, whose `LOW` or `HIGH` name contains the text. Matching
ignores case, and `%`, `_` and `\` match only themselves. The text must be
1–200 bytes of plain text (no control or invisible characters). Same columns,
oldest first; on a pair a person decided, `DISSENT` shows the panel's
opinion, such as the verdict the person overrode. With no match it prints `no pairs match "<text>"`.

`decide` records `--verdict confirmed` or `--verdict rejected` on one pair:

- **Pair ref:** `--pair` is the `PAIR` column of `review`, 16 lowercase hex
  characters derived from the pair's internal key. It is opaque and safe to
  paste; the key itself embeds artifact names and is never printed. A ref
  that matches no pair of the tenant records nothing. `review` lists only
  pairs that need a person; use `review --name` to find the ref of any
  other pair, such as one the panel confirmed or rejected.
- **`--expect`:** required. The `EXPECT` value `show` printed for this pair.
  It identifies the state you read: the verdict, who decided it, its
  confidence, decision time, score, votes and dissent. If another person or
  a panel run changed the pair since, `decide` records nothing and says `pair
  <ref> changed since you viewed it: it is now ...`. Run `show` again, read
  the new reasoning, and decide with the new token. Queue bookkeeping
  (retries, leases, projection) does not change the token. Repeating a
  verdict the pair already holds from a person is accepted with any valid
  token. Without `--expect`, `decide` exits 2 and names the `show` command
  to run.
- **`--reviewer`:** required. The ID of the person recording the verdict,
  stored as `determined_by` on the verdict and on a confirmation's graph
  edge (at most 256 bytes, no control or invisible characters). It must be
  a registered, non-deleted reviewer of the tenant (`crosscodexd admin
  reviewer add`, see [Tenant administration](#tenant-administration));
  otherwise `decide` records nothing and names the command to run. It is not
  authenticated: like every `crosscodexd admin` command, `decide` trusts
  whoever can run it on the host.
- **Authority:** a human verdict outranks the panel, and automation never
  changes it. Any pair can be decided, including one the panel decided or
  another person decided; a panel verdict it overrides is kept as dissent.
  Repeating a pair's current human verdict changes nothing and prints
  `unchanged` (the original `determined_by` is kept), unless a later panel
  run disagreed with it (the pair is in `review`). Then `decide` with the same
  verdict re-affirms it: it records `--reviewer` and the new decision time,
  writes a fresh graph edge for a confirmation (the earlier human edge ends
  at the new decision time), prints `re-affirmed over the panel's later
  dissent`, and the pair leaves `review`. The panel's opinion stays as
  dissent.
- **Graph:** `decide` writes the verdict to the graph at once. A confirmation
  adds a `SAME_AS` edge with `determination_type` `human` and confidence 1;
  either verdict supersedes every other current `SAME_AS` edge between the
  two groups (the token-overlap candidate, a panel edge, an earlier human
  edge). It then prints the projection report: `recovered` (verdicts written
  to the graph), `orphaned` (confirmations whose groups are gone from the
  graph), `fenced` and `busy` (as for `adjudicate artifacts`).
- **Delays:** if an `adjudicate` run is writing the pair's previous verdict
  to the graph at that moment, `decide` records the verdict, prints that it
  reaches the graph when that run finishes or by re-running `decide` after a
  printed time, and leaves the pair to that run. If its own graph write
  fails, it says the verdict is recorded and when to re-run (up to
  `lease_duration` later). Re-running `decide` with the same arguments never
  records the verdict twice; it finishes the graph write.
- **Requirements:** neither command needs
  `analysis.artifact_adjudication.enabled`, an LLM gateway or NATS; they open
  only the database and the graph. `lease_duration` bounds how long one
  write may hold a pair, so it is validated (must be positive) even when
  adjudication is disabled, and a non-positive value fails config load.
- **Rebuilds:** `adjudicate artifacts --reproject` writes human verdicts back
  to a rebuilt graph along with the panel's.
- **Exit codes:** 0 on success, 1 on failure, 2 on usage errors.

### Tenant administration

```sh
crosscodexd admin tenant create  --tenant acme --display-name "Acme Corp"
crosscodexd admin tenant list
crosscodexd admin tenant inspect --tenant acme
crosscodexd admin tenant suspend --tenant acme
crosscodexd admin tenant resume  --tenant acme
crosscodexd admin tenant import  --file tenants.yaml
```

These commands connect as the least-privilege `tenant_admin` role, never the
app or owner credential. Set `database.tenant_admin_dsn` (or
`CROSSCODEX_DATABASE_TENANT_ADMIN_DSN`) to a DSN for that role.
`crosscodexd migrate` creates the role; set its password yourself. The commands
refuse to run while the DSN is empty.

- **`create`:** creates the tenant and its graph, or renames an existing one
  without changing its status. Prints `created` or `updated`. Display names
  must not be blank or contain control characters.
- **`suspend` / `resume`:** while suspended, the gateway refuses every request
  from the tenant except health checks, until `resume`. Queued pipeline work
  still drains. Prints `suspended` or `already suspended`, and `resumed` or
  `already active`. Both refuse a deleted tenant; run `tenant restore` first.
- **`import`:** applies a YAML file in one transaction, so either every tenant
  is created or renamed, or none is. Renaming a deleted tenant is refused,
  as with `create`:

  ```yaml
  tenants:
    - tenant_id: acme
      display_name: Acme Corp
  ```

Tenants and reviewers are never removed, because their judgements are
permanent. They are soft-deleted, and a deleted one can be hidden behind a
pseudonym:

```sh
crosscodexd admin tenant delete   --tenant acme --by alice --reason "contract ended"
crosscodexd admin tenant restore  --tenant acme --by alice --reason "contract renewed"
crosscodexd admin tenant hide     --tenant acme --by alice --reason "customer requested"
crosscodexd admin tenant unhide   --tenant acme --by alice --reason "audit follow-up"
crosscodexd admin reviewer add     --tenant acme --reviewer jdoe --by alice --reason "joined review team"
crosscodexd admin reviewer list    --tenant acme
crosscodexd admin reviewer delete  --tenant acme --reviewer jdoe --by alice --reason "left the team"
crosscodexd admin reviewer restore --tenant acme --reviewer jdoe --by alice --reason "rejoined"
crosscodexd admin reviewer hide    --tenant acme --reviewer jdoe --by alice --reason "privacy request"
crosscodexd admin reviewer unhide  --tenant acme --reviewer jdoe --by alice --reason "audit follow-up"
crosscodexd admin identity trace   --pseudonym hidden-reviewer-0123456789abcdef --by alice --reason "audit query"
crosscodexd admin identity export  --out /secure/crosscodex-audit-2026-10-22.jsonl
```

These also connect as `tenant_admin`. Every command except `reviewer list`
and `identity export` changes or reveals an identity, so it requires `--by` (who is acting, 1-256
bytes) and `--reason` (1-500 bytes), is signed with the attestation keys
(`attestation.private_key_path` and `attestation.public_key_path`) and is
recorded in the database's audit log. Without the keys or
`database.tenant_admin_dsn` the commands refuse to run and change nothing.

- **`tenant delete`:** the tenant's data and verdicts are kept, but the
  gateway and every service refuse it. Retention still applies to its job
  data. `create` cannot rename a deleted tenant.
- **`tenant restore`:** brings a deleted tenant back as `suspended`; run
  `crosscodexd admin tenant resume` to reactivate it. A hidden tenant must be
  unhidden first.
- **`reviewer add`:** registers a reviewer so `adjudicate artifacts decide`
  and `crosscodex admin cleaning decide` (which also needs the `reviewer`
  role) accept them. Prints `added`, or `already registered`. A deleted
  reviewer is restored with `reviewer restore`, not added again.
- **`reviewer delete` / `restore`:** a deleted reviewer's verdicts stay, but
  `decide` refuses new ones from them. Restoring makes them active again.
  On a deleted tenant, `reviewer add` and `restore` are refused; `delete`,
  `hide` and `unhide` still work.
- **`hide` / `unhide`:** only a deleted tenant or reviewer can be hidden.
  `hide` prints the pseudonym (`hidden-tenant-…` or `hidden-reviewer-…`),
  which then replaces the ID in `tenant list`, `reviewer list`, `retention
  scan --all-tenants` and `adjudicate artifacts show`. The pseudonym stays
  the same across unhide and hide again. Hiding is not erasure: the real ID
  remains in stored verdicts, graph edges and audit records. Tenant and
  reviewer IDs starting with `hidden-` are reserved.
- **`identity trace`:** prints the kind, tenant, identity, status and hidden
  flag behind a pseudonym. The lookup itself is recorded.
- **`identity export`:** writes the whole audit log to `--out` as JSON Lines,
  one event per line in `event_id` order, and prints `exported <n> identity
  events to <path>`. Each line has `event_id`, `occurred_at` (RFC 3339, UTC),
  `action`, `kind`, `tenant_id`, `identity_id`, `actor`, `db_user`, `reason`,
  `request` and `attestation` (base64 of the stored bytes, so their SHA-256
  can be recomputed) and `attestation_sha256`. The file is sensitive: it
  holds the real IDs of hidden tenants and reviewers, so store it securely.
  It is created with mode `0600` and never overwrites an existing file. It is
  written as `<path>.partial` first and moved into place only when complete;
  a failed export removes the partial file. It reads only, so it needs no
  `--by`, `--reason` or attestation keys. Run it before decommissioning a
  database (see [Decommissioning](../deploy/README.md#decommissioning)).
- **Exit codes:** 0 on success, 1 on failure, 2 on usage errors.

## External Cron Example

When `retention.scan_schedule` is left empty, drive scans from an external
scheduler using the daemon one-shot. Example crontab entry running a nightly
scan of every tenant at 02:00:

```cron
0 2 * * *  crosscodexd admin retention scan --all-tenants >> /var/log/crosscodex/retention.log 2>&1
```

To scan only one tenant, use `--tenant acme` in place of `--all-tenants`. Do not
schedule both at the same time: non-dry-run scans share one global lock, so one
of them would fail every night (see [Backups](../deploy/README.md#backups)).

Artifact deduplication runs the same way. Reconcile first, then adjudicate:

```cron
0 3 * * *  crosscodexd admin reconcile artifacts --all-tenants >> /var/log/crosscodex/reconcile.log 2>&1
30 3 * * * crosscodexd admin adjudicate artifacts --all-tenants >> /var/log/crosscodex/adjudicate.log 2>&1
```
