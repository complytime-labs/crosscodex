// Package worker implements the LLM Worker Service that executes LLM tasks
// received via NATS.
//
// # Architecture
//
// Workers are adapters with no durable state. They subscribe to NATS work
// subjects as a queue group; NATS distributes tasks round-robin across
// workers in the same group. Each task is self-contained: the worker
// deserializes the payload, builds an LLM request, calls the gateway, and
// publishes the result. No prompt registry, database, or inter-worker
// coordination is needed.
//
// # Tasks in Flight
//
// A worker runs up to worker.max_in_flight tasks at once (default 1). Its one
// work subscription puts each task in the worker's queue (see Sharing the
// Worker Between Jobs), and a scheduler goroutine starts the task whose turn
// it is on its own goroutine whenever a slot is free. Retry and abandon
// handling stay per task. Stop drains the subscriptions, drops the tasks
// still queued (counting them in worker.tasks.dropped with reason
// "worker_stopping"), and waits for running tasks until its context ends.
//
// # Sharing the Worker Between Jobs
//
// The analysis engine publishes every task of a stage at once, and all
// tenants' and jobs' tasks reach a worker through the one wildcard queue
// subscription, in publish order. Started in that order, a small job's tasks
// would wait behind every task of a large job published before them: a
// 3 x 3-control job started 20 minutes into a 61 x 219-control job waited
// more than three hours for its first task.
//
// So the worker queues the tasks it receives in one FIFO lane per (tenant,
// job), keyed by the work subject's tokens, and starts them by turns
// (fairQueue): turns rotate between tenants with queued tasks and, within a
// tenant, between its jobs; a turn starts up to worker.tasks_per_turn tasks
// back to back from one job. A tenant or job that arrives joins the rotation
// last. A job's tasks still start in publish order, so a stage's grouping by
// model (internal/analysis, Dispatch Order) holds within each turn; between
// turns of jobs naming different models, a model server that loads models on
// demand swaps models, which a larger tasks_per_turn makes rarer.
//
// Fairness is two-level on purpose: one tenant running many jobs gets one
// turn per round, the same as a tenant running one, so it cannot crowd
// another tenant out; jobs of one tenant share that tenant's turns.
//
// Only this worker's queue is shared out. NATS spreads a queue group's
// tasks across its workers as they are published, and each worker shares
// its own slots between the jobs it received tasks of. The queue holds at
// most worker.max_queued_bytes of messages; at the bound, the subscription's
// delivery goroutine waits for room, so further tasks wait unshared in the
// NATS client's pending queue as they did before the queue existed. The
// gauges worker.queue.tasks and worker.queue.bytes report the queue. It is
// in memory, like the NATS pending queue it drains: a crashed or stopped
// worker loses it, the stages waiting for those tasks fail by their timeouts,
// and a resumed job republishes them.
//
// # Abandoned Collections
//
// Every worker also subscribes, outside the queue group, to
// natsbus.AbandonedSubjectFilter. An analysis collection that gives up
// (timeout, cancelled job, failed dispatch) publishes one abandon naming its
// collection ID, which it also sent with each task in the X-Collection-Id
// header. The worker remembers abandons in a bounded in-memory set (at most
// worker.max_abandoned_collections, each for the WithAbandonTTL duration, fed by
// pipeline.stage_timeout) and drops a matching task before any LLM call,
// with no result and no progress tick, counting it in worker.tasks.dropped.
// The key is the collection, not the job, so a resumed job, which reuses its
// job ID with new collections, is never affected. Malformed control messages
// are dropped, logged and counted; see handleAbandoned.
//
// # Usage
//
// Obtain a WorkerConfig from the service configuration:
//
//	daemonCfg := cfg.ServiceConfig()     // populates daemonCfg.Worker.LLM = cfg.LLM
//	workerCfg := daemonCfg.Worker
//	workerCfg.QueueGroup = "llm-workers" // optional override
//
//	w := worker.New(natsClient, llmClient, workerCfg,
//	    worker.WithTelemetry(tp, mp), worker.WithLogger(logger),
//	    worker.WithAbandonTTL(cfg.Pipeline.StageTimeout))
//
//	if err := w.Start(ctx); err != nil { ... }
//	defer w.Stop(ctx)
//
// # Thread Safety
//
// Worker is safe for concurrent use. Tasks run concurrently, up to
// worker.max_in_flight; the only state they share is the mutex-guarded set of
// abandoned collections and the in-flight slots and queue of the current
// Start.
//
// # Error Handling
//
// Errors are published as results with an X-Error header, matching the
// collector protocol. The X-Error value is chosen by errorCategory, or is
// invalid_message or unsupported_task_type for a message the worker cannot
// run. The natsbus.ResultError* codes (output_truncated, timeout,
// rate_limited, invalid_payload, audit_failed, tenant_mismatch, llm_error)
// are the classified ones; errorCategory's other values
// (tenant_config_error, unknown) are not. The collector retries by the code,
// and a task that fails for good is shown in `crosscodex run status` under
// the code as its reason when it is a classified one, and as other when not
// (analysis.FailureReason). The worker never crashes on a bad task; it reports the
// error and moves on. See ErrInvalidMessage, ErrUnsupportedTaskType,
// ErrInvalidPayload, ErrLLMCall, ErrTenantConfig.
//
// Every result, success or error, echoes the task's X-Retry-Count (the
// attempt it answers) and is published with natsbus.Client.PublishConfirmed,
// so the NATS server confirms it received it within nats.publish_ack_timeout.
// An unconfirmed result is published once more (deliverResult); the
// collector ignores the duplicate. A result that still fails is logged and
// counted as publish_error, and the collector re-sends the task once the
// pool is silent for analysis.engine.task_timeout.
//
// # Audit Emission
//
// LLM audit events are published via NATSAuditEmitter, which implements
// llmclient.AuditEmitter. Service binaries must construct a NATSAuditEmitter
// and pass it to llmclient.New to enable compliance audit trails:
//
//	emitter := worker.NewNATSAuditEmitter(bus, logger)
//	llm, err := llmclient.New(cfg.LLM, llmclient.WithAuditEmitter(emitter))
//	w := worker.New(bus, llm, cfg.Worker, worker.WithAbandonTTL(cfg.Pipeline.StageTimeout))
//
// Audit events are stored durably: a failure to store one is logged, counted
// via the crosscodex.worker.audit.failures.total metric, and returned to the
// caller, so the LLM call fails with llmclient.ErrAuditFailed and is not
// retried.
//
// # NATS Handler Contract
//
// handleMessage always returns nil to NATS. Returning a non-nil error would
// trigger NATS redelivery, creating infinite retry loops for permanently
// invalid messages (malformed payloads, unsupported task types). Instead,
// errors are published as results with X-Error headers so the upstream
// collector can handle them. This is a deliberate design choice, not a bug.
package worker
