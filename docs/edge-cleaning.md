# Edge Cleaning

Commands for finding and retiring redundant, contradictory and stale mapping verdicts. Design and signal rules: [Edge Cleaning](dev/cleaning.md).

Detect redundant, contradictory and stale mapping verdicts, then review them. A verdict is one job's judgement of one control pair, written as `<job>:<source>:<target>`; a finding is what a signal raised about one or more verdicts. Retiring a verdict supersedes its graph edges (sets `valid_to`); nothing is deleted, so as-of queries still show the history. Retiring changes only the graph (the `crosscodex crosswalk` export and graph queries): `crosscodex results`, which reads `vote_summaries`, still lists retired verdicts, each marked with its cleaning state (see [Reading a job's mappings](../README.md#8-read-a-jobs-mappings)).

`crosscodexd` serves `EdgeCleaningService` in role `all`, and in role `gateway`, which forwards it to the `graph` role (see the [development history](pre-0.0.1-history.md)). The embedded daemon fails the commands with `Unavailable` and says edge cleaning needs the crosscodexd daemon; the daemon's other roles serve no gateway, so they have nothing to call.

```sh
# 1. Preview (changes nothing). The output ends with the exact apply command.
crosscodex admin cleaning run --tenant acme

# 2. Apply the previewed plan; the token binds the apply to that plan.
crosscodex admin cleaning run --apply --expect <token> --tenant acme

#    If the graph write of an apply or decision stopped part-way, finish it.
#    No token, no catalog scope.
crosscodex admin cleaning run --resume --tenant acme

# 3. List findings; filter with --signal, --status, --source-catalog with --target-catalog.
crosscodex admin cleaning findings --tenant acme --status pending

# 4. Read one finding. The output ends with the exact decide command and state token.
crosscodex admin cleaning show <finding-id> --tenant acme

# 5. Decide with that state token.
crosscodex admin cleaning decide <finding-id> --verdict dismiss \
  --rationale "false positive" --expect <state-token> --tenant acme
```

- **Preview and apply.** `run --apply` recomputes the plan and refuses it, writing nothing, unless its token equals the preview's. The token covers the scope, the tenant's effective cleaning policy and every planned finding with its evidence and edges, so a policy change, or a graph or findings change that alters the plan, refuses the apply: preview again. `--source-catalog` and `--target-catalog` (both or neither) limit a run to one catalog pair, in either direction; pass the same pair to the apply.
- **Unfinished graph writes.** If the graph write of an apply or decision stops part-way, the command fails with `FailedPrecondition`, saying how many findings were applied to the graph out of how many and to run `run --resume`; a failed decide also says the decision was recorded, so do not decide again. While any recorded change is not yet applied to the graph, preview, apply and decide are refused and tell you to run `run --resume`.
- **Decide.** `--verdict` is `retire`, `dismiss` or `restore`. `retire` is allowed from `reported`, `pending`, `dismissed` or `restored`; `dismiss` from `reported` or `pending`; `restore` from `retired`. A `cleared` finding takes no decision. `--retire-verdict <job>:<source>:<target>` (repeatable, `retire` only) names which of the finding's verdicts to retire; without it, `retire` removes the verdicts the signal targets, and a finding whose signal targets none (`equivalence_fanout`) needs it. A decision against a finding that changed since `show` is refused: run `show` again and use the new state token. `--rationale` is required and may not be blank.
- **Stale findings are per job.** `stale_prompt` and `stale_model` raise one finding per job, not per verdict: `show`, `findings` and `run` print the job's catalogs, when it completed and how many of its live verdicts the run read, and the detail lists each stale stage's recorded and current value. Its ID depends only on the signal and the job, so retiring or restoring one of the job's verdicts through another finding does not re-raise a dismissed one; a change to a stale stage or its values does. Under action `retire`, and for a reviewer's `retire`, it removes the job's live verdicts (all of them count against `max_retire_per_run` on a run), or only those `--retire-verdict` names, which must be among them; `restore` recreates exactly what was retired, whatever the job's size.
- **Restore.** Restoring recreates each retired edge as a new live edge with a new ID, derived from the retired edge and the restore decision; the retired edge stays superseded. See the `mapping_id` entry in the [development history](pre-0.0.1-history.md).
- **Statuses.** `reported` (listed only), `pending` (in the review queue), `retired`, `dismissed`, `restored`, and `cleared` (a later pass over its catalog pair no longer detects it).
- **Roles.** `run` needs `admin`. `findings` and `show` need `reviewer` or `admin`. `decide` needs `reviewer`, which `admin` does not include, and the caller must be an active reviewer of the tenant (`crosscodexd admin reviewer add`). Grant `reviewer` with an `auth.x509_mappings` entry for the reviewer's own certificate, not the admin's (see [Key Configuration Examples](../README.md#key-configuration-examples)); a caller without it is refused with `PermissionDenied`.
- **Signing.** Apply and decide sign what they record as in-toto links with `attestation.private_key_path` and `attestation.public_key_path`, whatever `attestation.enabled` says. With either path empty, apply and decide are refused with a message naming both settings; preview, resume, `findings` and `show` still work. With both set but not loadable as a key pair, `crosscodexd` in role `all` refuses to start.
- **JSON.** `--json` prints the response with the proto field names (snake_case), including zero counts and empty lists; protojson renders 64-bit integers such as `summary.skipped_edges` as strings.

The policy lives in the `cleaning` config section. Each signal's `action` is `report` (record the finding), `human` (queue it as `pending` for a reviewer) or `retire` (retire its target verdicts on apply). Defaults:

```yaml
cleaning:
  max_retire_per_run: 1000        # at least 1; an apply that would retire more verdicts is refused
  signals:
    equivalence_fanout:           # a control EQUIVALENT to two or more controls of one other catalog
      action: report              # report or human; retire is rejected
    cross_job_contradiction:      # jobs disagree on a pair; targets every verdict but the latest job's
      action: report
    low_agreement:                # the panel's agreement_fraction is below the threshold
      action: report
      min_agreement_fraction: 0.5 # (0, 1]; valid only on low_agreement
    conflicts_with:               # a CONFLICTS_WITH verdict
      action: report
    stale_prompt:                 # a job stage's prompt version differs from the one the tenant resolves now
      action: report
    stale_model:                  # a job stage's panel aliases or llm.model_revisions changed since
      action: report
  tenant_overrides:
    acme:
      max_retire_per_run: 200
      signals:
        conflicts_with:
          action: human
```

Every field is tenant-overridable: `max_retire_per_run` and each signal's `action` and `min_agreement_fraction`. An unset override field inherits the global value, and overrides are validated like the globals. A stage that predates recording, or a prompt version unknown on either side, is never stale.

See [Edge Cleaning](dev/cleaning.md) for the signal rules, tokens, write order and the audit record.

## Re-projecting after a graph rebuild

A rebuilt graph (the rebuild runbook in [`docs/dev/design-principles.md`](dev/design-principles.md#graph-data-model)) holds every new job's edges live again, while the stored findings and determinations still say `retired` or `restored`. `crosscodexd admin cleaning --reproject` writes them back. It runs on the host like the other one-shots, opens the database and graph, and makes no LLM call and no NATS connection.

```sh
crosscodexd admin cleaning --reproject --tenant acme --dry-run   # preview, writes nothing
crosscodexd admin cleaning --reproject --tenant acme
crosscodexd admin cleaning --reproject --all-tenants
```

- **Preview first.** Both engines (cleaning findings, then mapping reviews) print counts, `retired N, relinked N, staled N, in_sync N`, and one line per item that is not in sync; with `--dry-run` each line starts with `would`. Without `--dry-run`, both engines first run as a dry run, and if either refuses, nothing is written.
- **Actions.** `retire`: a retired finding's or invalid review's verdict has a live edge again, so it is superseded (at the decision's time, or at the edge's `valid_from` when that is later). `relink`: a restored verdict's stored edge IDs are replaced with its live edges. `stale`: the verdict is gone, because the graph was rebuilt from new jobs. `in_sync`: nothing to do.
- **Which decision wins.** Within each engine the latest decision wins: among the findings that target a verdict, its latest retire or restore decision; for a mapping, its latest determination. The engines do not compare decisions with each other. Each replays its own latest decision, cleaning first, so when both have decided on one verdict, the verdict ends up retired if either engine's latest decision retires it.
- **Stale.** A verdict is gone, and its finding or review `stale`, only when the graph holds no `SEMANTIC_MATCH` edge of it at all (its source, target and job), live or superseded, under any edge ID. An edge the other engine retired in the same run counts as present. For a review, its original edge (ID equal to `mapping_id`) or any of its stored edge IDs also count, and the review stays `in_sync`. A finding or review whose job retention purged has no verdicts left to read, so its live edges cannot be retired. It is judged by its stored edge IDs and the graph's edges of its verdict, and is `stale` only when the graph holds none of them. A stale finding or review takes a signed record (`decided_by` is `reproject`, naming the missing verdicts) and no decision. A later cleaning pass that detects the finding again raises it as `new`. Run a new pass afterwards (`crosscodex admin cleaning run`, then `--apply`) to raise findings on the new jobs' verdicts.
- **Refusals.** It refuses, writing nothing, while a finding or determination is not yet applied to the graph (run `crosscodex admin cleaning run --resume`, or record a determination, which first applies the outstanding ones). Without `--dry-run` it needs `attestation.private_key_path` and `attestation.public_key_path`.
- **`--all-tenants`** covers active tenants only and needs [`database.tenant_admin_dsn`](daemon-administration.md#tenant-administration); a failing tenant does not stop the rest, as for the other one-shots. A second run reports every item `in_sync`.
