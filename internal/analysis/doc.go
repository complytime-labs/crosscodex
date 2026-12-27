// Package analysis implements the Analysis Engine service that orchestrates
// analyzer execution via NATS.
//
// # Architecture
//
// The Engine composes two focused components behind interfaces:
//
//   - Dispatcher — publishes analyzer tasks to NATS work subjects. Owns
//     serialization and header injection. Knows nothing about results.
//   - Collector — subscribes to NATS result subjects, collects results,
//     handles per-task retry via the Dispatcher, and fails the stage when
//     neither a result nor any worker progress arrives within the timeout.
//     Knows nothing about DAGs or analyzers.
//
// This separation provides independent testability (mock each component's
// direct dependencies only) and a future distribution seam (swap NATS
// implementations without touching DAG logic).
//
// # Usage
//
//	engine := analysis.NewWithNATS(registry, natsClient, cfg, taskTypes,
//	    analysis.WithTelemetry(tp, mp),
//	    analysis.WithStageReporter(analysis.NewNATSStageReporter(natsClient)),
//	)
//
//	result, err := engine.Execute(ctx, analysis.ExecutionRequest{
//	    JobID:         jobID,
//	    AnalyzerNames: []string{"classify", "embedding"},
//	    Input:         control,
//	})
//
// # Thread Safety
//
// Engine is safe for sequential use. Concurrent Execute calls require
// external synchronization — the Engine itself holds no mutable shared
// state, but the underlying DAG construction is not goroutine-safe.
//
// # Dispatch Order
//
// The Engine dispatches a stage's tasks grouped by the model alias each
// payload names, in the analyzer's panel order (analyzer.Panelled), then
// any other model in first-seen order, keeping generated order within a
// model. Workers start one job's tasks in the order they were published
// (other jobs' tasks take turns between them; see internal/worker, Sharing
// the Worker Between Jobs), and a model server that loads models on demand
// pays a model swap whenever consecutive tasks name different models;
// analyzers generate a panel's tasks per pair or control, every model in
// turn, so the generated order swaps on nearly every task.
// Only the queue order changes: the collection expects the same tasks, and
// results are collected in arrival order as before.
//
// Retries are not grouped: the Collector redispatches them one at a time,
// after a backoff, as each failure arrives, so there is no batch to order.
//
// Stages at the same DAG level (relationship and requires both follow
// embedding, say) share the worker queue. With
// analysis.engine.sequential_stages (the default) the Engine runs them one
// after another, in the level's alphabetical order (analyzer.DAG.Levels),
// each to the end of its collection, so the queue holds one stage's model
// batches at a time and a server that holds one large model at a time keeps
// one model loaded per batch. A failed stage does not stop the next; a
// cancelled job skips the stages not yet started. With it off they run
// concurrently and their tasks interleave: each stage's own tasks are
// grouped, but the queue as a whole is not, which suits a server that can
// hold every stage's models at once. Either way, other jobs' tasks take
// turns in the same queue.
//
// Grouping changes one stage outcome, deliberately. A panel model that fails
// every call now returns its failures back to back, with no success from the
// other models in between, so once they have run for SuccessTimeout (see Stall
// Detection below) the stage fails with that model's error class
// (llm_unavailable, or llm_output_truncated) and its advice. Interleaved,
// the other models' successes kept resetting the window and max_error_rate
// absorbed the failing third, so the stage finished silently on a two-model
// panel. A panel member failing every call is a configuration fault: fix or
// remove that model, or raise analysis.engine.success_timeout. A model whose
// failures are intermittent among its own successes does not trip it.
//
// # Error Handling
//
// Three layers: per-task retry (exponential backoff with jitter), per-analyzer
// failure (marks stage failed, skips dependents), and partial results
// (aggregates successes, flags incomplete). See ErrTaskTimeout,
// ErrRetryExhausted, ErrAnalyzerFailed, ErrDependencyFailed.
//
// A task whose model gave no answer within max_tokens
// (llmclient.ErrOutputTruncated) is a failed task like a timed-out one, so
// long as no more than analysis.engine.max_truncated_rate of the stage's
// dispatched tasks truncated: the stage aggregates the others, the failure
// breakdown counts it as output_truncated, and the engine logs one warning
// per stage. A model whose reasoning cannot be turned off truncates now and
// then at random. When the share is strictly greater than the rate (with 0,
// on any truncation), the budget or the model's reasoning is misconfigured,
// and the stage fails with the llmclient.ErrOutputTruncated stage error and
// its advice instead of aggregating.
//
// # Stall Detection
//
// CollectRequest.Timeout (analysis.engine.task_timeout) is an idle timeout
// over the whole worker pool, not over one stage. Concurrent stages, jobs
// and daemons share one queue group of workers, so a stage can receive no
// result of its own for a long time while the pool is busy with another's
// tasks. Every worker publishes a tenant-free tick on
// natsbus.WorkerProgressSubject after any task result it publishes, success
// or error (including an error that will be retried); it sends no tick when
// the result publish fails or the task is dropped before any result (a
// message without a valid tenant, say). The Collector resets the idle timer
// on any task result or worker progress. Ticks never count as results.
//
// When the pool has been silent for Timeout, nothing is running or queueing
// this collection's pending tasks (a task's LLM call must end within
// Timeout), so their results or work messages were lost: core NATS delivers
// at most once. The Collector re-sends each pending task (resendLost) as its
// next attempt from the CollectRequest.MaxRetries budget, counted in
// analysis.tasks.retried with cause lost_result, and keeps waiting; it fails
// the stage with ErrTaskTimeout only when a pending task has used its
// budget. Workers echo a task's X-Retry-Count on its result, and the
// Collector ignores an error result of an attempt older than the current one
// (a late answer to a lost attempt), while a success of any attempt
// completes the task once. A busy pool never triggers a re-send, because a
// pending task may only be queued behind other work.
//
// Because any busy pool resets the idle timer, it cannot catch a lost task
// while other work keeps the pool busy (work runs on core NATS: no
// redelivery after a worker crash or a dropped message).
// CollectRequest.StageTimeout (pipeline.stage_timeout, set with
// WithStageTimeout) does: it caps the whole collection, nothing resets it,
// and past it the stage fails with ErrStageTimeout, keeping the results
// received so far. A tick, forged or legitimate, can delay a stage's failure
// at most until that cap. A collection without a positive StageTimeout is
// refused with ErrNoStageTimeout.
//
// A failed task result carries a natsbus.ResultError* code in its X-Error
// header. The collector matches the code exactly (classifyResult; an unknown
// code is ErrTaskFailed, and the worker's text is never echoed) and retries by
// cause (retryCause), up to CollectRequest.MaxRetries with backoff: rate
// limits and other failures are re-sent; a timeout only when
// CollectRequest.RetryOnTimeout (analysis.engine.retry_on_timeout), as the
// provider may already have billed it; a truncated answer, an invalid
// payload (ErrTaskInvalid) and a tenant mismatch (ErrTenantMismatch) never.
// analysis.tasks.retried counts re-sends by cause.
//
// A task that fails for good is reported to CollectRequest.Progress
// (ProgressObserver.TaskFailed) and counted in analysis.tasks.failed with its
// FailureReason, a closed set (failure.go): the worker's code when it is a
// classified one, other for any other code, invalid_result for a result body
// that could not be read, and redispatch_failed for a retry or re-send the
// collector could not send. The model is the one the task's payload names,
// never parsed from the task ID, and "" when it names none.
//
// Error results reset the idle timer too, and so do the ticks they cause, so
// a stage whose every LLM call fails (the model gateway is down) would grind
// through its tasks until the stage cap. CollectRequest.SuccessTimeout
// (analysis.engine.success_timeout) stops it: once the collection's results
// have been failures only, with no success, for SuccessTimeout, counted from
// the first failure after its last success, while its own failures are still
// arriving (the latest within Timeout), it fails with a NoSuccessError
// (ErrNoSuccessfulResult). The engine fails the stage with a StageError of
// that class, which the pipeline classifies as llm_unavailable, or, when the
// last failure was a truncated answer and more than
// analysis.engine.max_truncated_rate of the results received were, with the
// llmclient.ErrOutputTruncated stage error and its advice. Every error result counts, retried or not;
// ticks and other collections' results never reset it. A collection whose
// own results stop, starved behind another's queue or silent, is left to
// Timeout and StageTimeout. A failure more than Timeout after the previous
// one restarts the window, so a resumed collection trips only after a full
// window of failures arriving again. A
// collection without a positive SuccessTimeout is refused with
// ErrNoSuccessTimeout. Because a stage is dispatched grouped by model (see
// Dispatch Order), one panel model failing every call meets this window
// with no other model's success in between, and fails the stage.
//
// # Abandoned Collections
//
// A collection that ends without every expected result (ErrTaskTimeout,
// ErrStageTimeout, ErrNoSuccessfulResult, a cancelled context, which is how CancelJob reaches a
// running stage, or a failed Dispatch) leaves tasks queued on the worker
// pool whose results nobody will read, and each one is a billed LLM call.
// The collection then publishes exactly one tenant-scoped control message on
// natsbus.AbandonedSubject and stops its pending retries, and every worker
// drops the collection's tasks before calling the LLM. A collection that
// completes after re-sending a lost task publishes it too: a copy of that
// task may still be queued.
//
// The abandon is keyed by CollectionHandle.CollectionID, a random UUID that
// PrepareCollect creates for each collection and the Dispatcher sends with
// every task (the X-Collection-Id header), not by the job: a resumed or
// retried job reuses its job ID, so a job-scoped abandon could drop the
// tasks of a legitimate later run. A failed abandon publish is logged and
// counted in analysis.collections.abandoned and never changes the stage's
// error.
package analysis
