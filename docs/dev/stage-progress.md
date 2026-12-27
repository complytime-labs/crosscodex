# Stage task progress

How `run status` knows how many tasks a stage has finished. User-facing meaning of the counts is in the README ("Seeing progress"). Table: `job_stage_progress` (baseline migration `001_initial_schema`, see [migrations.md](migrations.md)). Metrics: [telemetry.md](telemetry.md).

## Flow

```text
collector (internal/analysis)  --events-->  stageProgress  --deltas-->  ProgressStore  -->  job_stage_progress
 success / retry / final failure            in-memory sum    every flush interval          one row per (tenant, job, stage)
                                                             and once at stage end                      |
                                          GetJob (internal/pipeline) --JobStage.progress--> gateway --> crosscodex run status
```

1. The engine builds one `stageProgress` per stage after it has split the stage's tasks into cache hits, other pre-built results and tasks to dispatch (`Start(total, preBuilt, cacheHits)`). `total` is dispatched plus pre-built tasks. Pre-built results, which include cache hits, count as succeeded but never as a worker success, so they do not set `last_success_at`.
2. The collector reports each event to the observer as it handles it: `TaskSucceeded`, `TaskRetried` (a retry after an error result, or a re-send of a task whose result was lost, see [audit-streams.md](audit-streams.md#task-results-lost-messages-and-re-sends)) and `TaskFailed(reason, model)` (a task's final failure after retries, including the missing-original-task and failed-redispatch paths; without those `done` would never reach `total`). See [Why tasks failed](#why-tasks-failed).
3. A ticker goroutine writes the pending delta every `analysis.engine.progress_flush_interval` (default 10s) while there are new events. `Finish` stops it and writes once more, on a context detached from the stage's cancellation and bounded to 30s, so a cancelled or failed stage still records its final counts. Both completion paths call `Finish` before the stage's output is completed; a deferred `Finish` covers every other exit.
4. `PGStore.AddStageProgress` upserts the row inside a tenant-scoped transaction. `GetJob` reads the rows into `JobStage.progress`; `ListJobs` does not read them.

## A stage that runs again

The row describes the stage's **latest run**, never the sum of runs. A run is one pass of the engine over a stage: it rebuilds the stage's task list, answers what it can from the result cache and dispatches the rest. Nothing carries a collection across a restart, so a stage resumed after a crash or by `run retry --from-failure` re-dispatches all its tasks and the cache serves the ones whose results it holds; the cached tasks are counted again as `cached`, in the new run's own counts. Both resume paths therefore behave alike.

- **Replace delta.** `Start` marks the stage's first write `ProgressDelta.Replace`. `PGStore.AddStageProgress` then adds the delta's counts to zero and takes `last_success_at` and `last_waiting_at` from the delta alone (a run with no worker success shows `last success never`, as any fully cached stage does). The row is replaced in the one upsert statement, so no read-modify-write is involved. The mark stays on the pending delta until a write succeeds, so a failed first write still starts the row over, and a write that committed but whose response was lost is replayed as a replacement, not added twice. Later writes of the run add as before.
- **Late deltas of the earlier run.** Nothing in a delta names its run. What keeps an earlier run's delta from landing after the replacement is order: a run's final write (`Finish`) completes before its stage returns, and a stage runs again only after the job's execution ended (the retry or the restart starts a new one). A daemon process that is still alive after the job moved to another process (a split brain the pipeline does not otherwise allow) could add stale counts; the figures are operational, as under "Accepted limit" below.
- **`ResetStagesFrom`.** `run retry --from-failure` resets the failed stage and every later one in one transaction. It deletes their progress rows in that transaction, so `run status` shows no stale counts while the stage waits to start, and a stage that now dispatches nothing (no row is written for it) does not keep the earlier run's row. Stages before the failed one are not reset and keep their rows.
- **A running stage between runs.** After a daemon crash the stage keeps the dead run's counts until the new run's first write. That write happens at the first flush (`analysis.engine.progress_flush_interval`, default 10s) or at `Finish`.

## Why additive deltas

- **Within a run.** The writer sends only what happened since its last write and the database adds it (the first write replaces, see above).
- **No read-modify-write.** There is no read of the stored value, so no lost update, and `last_success_at` takes `GREATEST` of the stored and delta times. `total` is the exception: it replaces the stored value with the latest run's task count.
- **Failed writes lose nothing.** A failed write puts its delta back into the pending one, merged with events that arrived meanwhile, so the next write carries both.

## Accepted limit: lost commit responses

The store has no idempotency key. If a write commits but the response is lost (the connection drops after `COMMIT`), the engine sees a failure, re-queues the delta and the next write adds it again. The counts of that one delta are then double. The figures are operational, not evidence (nothing attests them and no result depends on them), and a stage's results are unaffected, so the limit was accepted over adding a per-write key and a table to deduplicate. Do not use these counts for billing or verification.

## Failure handling

- A failed write while the stage runs never fails the stage. It is logged at warn level and counted (`analysis.progress.flushes.total`, `outcome=failed`); the counts lag until a later write succeeds.
- A failed final write leaves the counts of a completed stage behind. The stage sets `Output.Metadata["progress_stale"] = "true"` (`MetadataProgressStale`). That metadata reaches only the NATS completion event (`internal/analysis/reporter.go`, the `metadata` field, which feeds the graph role's MATERIALIZE stream). `DBStageReporter` does not write it to Postgres, so `GetJob` and `run status` cannot show it: an operator learns of a stale stage from the log line and the failed-flush counter, not from the CLI.
- `AddStageProgress` writes only for a job of the context's tenant (`WHERE EXISTS` under row-level security) and returns `ErrNotFound` otherwise. A plain upsert would let the foreign key to `jobs` accept another tenant's job ID, which leaks that the job exists through the error and creates a row the other tenant's purge cannot see.

## Why tasks failed

`failures` (a `JSONB` column of `job_stage_progress`) breaks `tasks_failed` down by reason and model, so `run status` can say, for a completed job too, which models' answers a stage is missing and why.

- **Reason.** A closed set, `analysis.FailureReason` (`internal/analysis/failure.go`), the only definition: the worker's classified `X-Error` codes (`timeout`, `output_truncated`, `rate_limited`, `invalid_payload`, `audit_failed`, `tenant_mismatch`, `llm_error`, spelled as the worker logs them in `error_category`), `invalid_result` (a result body that could not be read), `redispatch_failed` (a retry or a re-send of a lost result that the collector could not send) and `other`. The header is untrusted bus input: `classifyResult` matches it exactly, and anything else, including the worker's unclassified codes (`tenant_config_error`, `unknown`, `invalid_message`, `unsupported_task_type`), is `other`. No text of the header is kept. `llm_error` is named only as the reason: for retries and the error category it is still an unclassified failure (`ErrTaskFailed`, re-sent up to `analysis.engine.max_retries`). A retried task counts once, with the reason of its last attempt.
- **Model.** The `model` field of the task's payload (the gateway alias), never parsed from the task ID, whose control IDs can hold `-`. `""` when the payload names none (classify), which the worker sends to `llm.default_model`. It is bounded when recorded to `analysis.MaxFailureModelBytes` (256, as `pkg/cleaning` bounds a panel alias) of valid UTF-8 without NUL, which JSONB cannot hold, and cleaned for display by the CLI.
- **Stored shape.** An array of `{"reason", "model", "count"}` objects, one per (reason, model), stored ordered by count descending, then reason and model in byte order (`COLLATE "C"`, as Go compares). `GetJob` returns the same order, which `StageProgressToProto` produces by sorting, so the API's order does not depend on the stored one. An array rather than an object keyed by reason and model keeps it unambiguous for any model string. The table's `job_stage_progress_failures_check` refuses a non-array.
- **Merge.** `AddStageProgress` unnests the stored array (none on `Replace`) and the delta's, sums the counts per (reason, model) and aggregates them back, in the same upsert as the counters; there is still no read-modify-write.
- **Invariant.** For every stage, the counts sum to `tasks_failed`. The accumulator keeps `ProgressDelta.Failures` beside `Failed`, through a failed write's re-queue too (a property spec checks it). `AddStageProgress` refuses a delta that breaks it, or carries an unknown reason, an oversized model or a non-positive count, with `ErrInvalidStageFailures` and writes nothing. `GetStageProgress` checks the stored value the same way (a CHECK cannot look inside the array) and returns that stage with its counts, no breakdown and `FailuresUnavailable` set, logging the cause once (tenant, job, stage) since the caller never sees it. An unreadable breakdown degrades one stage's display; it does not make the job's status unreadable. It arises without tampering when an older `crosscodexd` (which wrote no breakdown) writes `tasks_failed > 0` to a schema that has the column. `ErrInvalidStageFailures` wraps `analysis.ErrInvalidFailureBreakdown`, the sentinel next to `ProgressStore`: when the store refuses a delta's breakdown, `stageProgress.flush` drops the breakdown and its failed count, logs that, and writes the rest of the delta at once, instead of re-queuing a delta that would be refused forever.
- **API.** `StageProgress.failures` (`StageFailure`: `reason`, `model`, `count`) and `StageProgress.failures_unavailable`; `run status` prints them under "Failed tasks" and in `--json` as `stages[].progress.failures` and `.failures_unavailable`.
- **Display.** `cmd/crosscodex` `writeFailedLines` explains each listed stage from its status: a `COMPLETED` stage aggregated only its successful results (`Engine` passes the successes to `Aggregate` and marks the output `incomplete`), so its failed tasks' pairs or controls were judged without them; a `FAILED` or `CANCELLED` stage produced no results. The engine stops a stage on any truncated answer, when every task failed, and on the no-success window, so those never complete.

## Waiting while the workers run other work

`last_waiting_at` (a column of `job_stage_progress`) tells `run status` that a running stage is waiting for its turn on workers busy with other work (workers share their slots between jobs by turns; see the package doc of `internal/worker`, "Sharing the Worker Between Jobs"). The collector reports two more events to the observer: `WorkerResult` for every message on the collection's result subject, and `WorkerTick` for every worker progress tick (`natsbus.WorkerProgressSubject`, tenant-free, one per result any worker publishes). Ticks beyond the stage's own results are tasks that were not the stage's.

- **Sampling.** Each flush samples the stage's result count and the excess of ticks over it. The interval between two flushes was a wait when the stage got no result in it and the excess grew in it and is still above the interval's start at the next flush. The second check is needed because a tick can be handled just before the result it follows (different subscriptions): growth the next sample takes back was the stage's own result on its way. The wait is recorded at the next flush, as `LastWaitingAt` = the interval's end, so it is one interval late.
- **Why "no result in the interval".** A stage that shares the workers gets results between other jobs' tasks; recording other work alone would make every sharing stage look stuck. Requiring a whole interval without a result of its own also keeps `last_waiting_at` comparable with `last_success_at`: no success can fall inside a recorded wait.
- **Storage.** `last_waiting_at` keeps the later of the stored and the delta's time (`GREATEST`), like `last_success_at`.
- **What it reveals.** That some worker finished some task that was not this stage's while this stage got nothing, at flush granularity. Not the tenant, job, count or kind of that task. The tick carries no payload, and the stored value is a timestamp in the job owner's own row.
- **Limits.** A lost result (core NATS has no redelivery) leaves its tick unmatched, so an interval holding it can be recorded as a wait. With `worker.max_in_flight` above 1, a stage whose own task is running while other slots finish others' tasks is recorded as waiting too. Both only shift a display hint.
- **Display.** `cmd/crosscodex` `waitingForWorkers`: a `RUNNING` stage with `tasks_done < tasks_total` and `last_waiting_at` after `last_success_at` (or no success) is listed under "Waiting for workers".

## Where it does not run

- **Embedded mode** builds no analysis engine (`localPipelineBackend` records jobs and runs nothing), so it writes no progress rows itself. Its `GetJob` still shows the rows an engine already wrote to the same database.
- Without a `ProgressStore` (`WithProgressStore` not given) the engine builds no observer and the collector's progress hook is nil.
- Jobs that ran before `job_stage_progress` existed have no rows, and stay without.

## Changing it

- A new failure reason is a new member of `analysis.FailureReason` (and `failureReasons`), set where the collector learns it, and listed in the `StageFailure.reason` comment in `pipeline.proto`, the README ("Seeing progress") and `docs/dev/telemetry.md`. Stored values need no migration: the store checks reasons against the set when it reads.
- A new count is a new column: in a new migration after the first release; before it, in place in `001_initial_schema` plus an entry in `baselineColumns` (`pkg/db/role_check.go`), as for `last_waiting_at` ([migrations.md](migrations.md#editing-policy)), a field of `ProgressDelta` and `pb.StageProgress`, a term in the `SET` list of `AddStageProgress` (with the `CASE WHEN $12` reset that a `Replace` delta applies), and a field of `stageProgressJSON` and `writeProgressLines` in `cmd/crosscodex`. Keep count columns `NOT NULL DEFAULT 0` with a `>= 0` check, and keep `tasks_done = tasks_succeeded + tasks_failed` (a table constraint).
- Keep the observer's methods non-blocking: they run on the collector's result and retry goroutines and, for `WorkerTick`, on the NATS callback of the worker progress subscription.
