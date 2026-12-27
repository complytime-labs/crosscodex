package analysis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// Collector subscribes to result subjects and collects task results.
//
// Collection is two-phase to avoid a publish-before-subscribe race in embedded
// NATS: PrepareCollect establishes the subscription and returns a handle, the
// caller dispatches tasks, then AwaitResults waits on the handle.
type Collector interface {
	PrepareCollect(ctx context.Context, req CollectRequest) (*CollectionHandle, error)
	AwaitResults(ctx context.Context, handle *CollectionHandle) ([]analyzer.TaskResult, error)
}

// NATSCollector implements Collector using a natsbus.Client.
type NATSCollector struct {
	bus    natsbus.Client
	logger *slog.Logger
	tracer trace.Tracer

	completeCounter metric.Int64Counter
	failedCounter   metric.Int64Counter
	retriedCounter  metric.Int64Counter
	collectLatency  metric.Float64Histogram
	// abandonCounter counts abandon control messages by task_type and
	// outcome ("published" or "publish_failed").
	abandonCounter metric.Int64Counter
	// noSuccessCounter counts collections failed with ErrNoSuccessfulResult,
	// by task_type.
	noSuccessCounter metric.Int64Counter
}

// NewNATSCollector creates a Collector backed by a NATS client.
func NewNATSCollector(bus natsbus.Client, opts ...CollectorOption) *NATSCollector {
	c := &NATSCollector{
		bus:    bus,
		logger: slog.Default(),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// CollectorOption configures a NATSCollector.
type CollectorOption func(*NATSCollector)

// WithCollectorTelemetry enables OTel tracing and metrics.
func WithCollectorTelemetry(tp trace.TracerProvider, mp metric.MeterProvider) CollectorOption {
	return func(c *NATSCollector) {
		if tp != nil {
			c.tracer = tp.Tracer("crosscodex/internal/analysis")
		}
		if mp != nil {
			meter := mp.Meter("crosscodex")
			c.completeCounter, _ = meter.Int64Counter(
				"analysis.tasks.completed",
				metric.WithDescription("Tasks completed successfully"),
			)
			c.failedCounter, _ = meter.Int64Counter(
				"analysis.tasks.failed",
				metric.WithDescription("Tasks that failed for good, after any retries, by reason (the closed FailureReason set) and model (the alias the task was sent to, \"\" for the default model)"),
			)
			c.retriedCounter, _ = meter.Int64Counter(
				"analysis.tasks.retried",
				metric.WithDescription("Task retry attempts"),
			)
			c.collectLatency, _ = meter.Float64Histogram(
				"analysis.collect.duration_ms",
				metric.WithDescription("Collector result collection duration in milliseconds"),
			)
			c.abandonCounter, _ = meter.Int64Counter(
				"analysis.collections.abandoned",
				metric.WithDescription("Collections that ended without all results, or completed after re-sending a lost task, by task_type and outcome of the abandon publish"),
			)
			c.noSuccessCounter, _ = meter.Int64Counter(
				"analysis.collections.no_success",
				metric.WithDescription("Collections failed because their tasks kept failing with no success for analysis.engine.success_timeout, by task_type"),
			)
		}
	}
}

// WithCollectorLogger sets the logger.
func WithCollectorLogger(logger *slog.Logger) CollectorOption {
	return func(c *NATSCollector) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// PrepareCollect establishes the result subscription and returns a handle for later awaiting.
// Call this BEFORE dispatching tasks to avoid publish-before-subscribe races in embedded NATS.
func (c *NATSCollector) PrepareCollect(ctx context.Context, req CollectRequest) (*CollectionHandle, error) {
	_, span := telemetry.StartSpan(c.tracer, ctx, "analysis.PrepareCollect")
	defer span.End()

	span.SetAttributes(
		attribute.Int("task.count", len(req.ExpectedIDs)),
	)

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("prepare collect: %w: %w", ErrNoTenant, err)
	}

	// Fail closed: worker progress ticks extend the idle timeout, so without
	// a stage cap a lost task would keep the stage waiting forever.
	if req.StageTimeout <= 0 {
		err := fmt.Errorf("prepare collect for job %s: stage timeout %s is not positive, so the stage would have no upper bound; "+
			"build the engine with analysis.WithStageTimeout fed by pipeline.stage_timeout: %w",
			req.JobID, req.StageTimeout, ErrNoStageTimeout)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	// Fail closed: without a success window, a stage whose every LLM call
	// fails keeps the idle timer alive with its error results and runs
	// until the stage cap.
	if req.SuccessTimeout <= 0 {
		err := fmt.Errorf("prepare collect for job %s: success timeout %s is not positive, so a stage whose every LLM call fails "+
			"would run until pipeline.stage_timeout; set CollectRequest.SuccessTimeout from analysis.engine.success_timeout: %w",
			req.JobID, req.SuccessTimeout, ErrNoSuccessTimeout)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	subject, err := natsbus.ResultSubject(tenantID, req.TaskType, req.JobID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("prepare collect: building subject: %w", err)
	}

	// A fresh ID per collection, never derived from the job: resume and
	// retry reuse job IDs, and an abandon must drop only this collection's
	// tasks (see CollectionHandle.CollectionID).
	collectionID := uuid.NewString()
	abandonSubject, err := natsbus.AbandonedSubject(natsbus.AbandonedCollection{
		TenantID: tenantID, TaskType: req.TaskType, JobID: req.JobID, CollectionID: collectionID,
	})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("prepare collect: building abandon subject: %w", err)
	}
	released := make(chan struct{})
	// redispatchMu makes "not yet released, so redispatch" atomic with
	// respect to release closing released: once release returns, no retry
	// can publish, so the abandon that follows it is the last word.
	redispatchMu := &sync.Mutex{}

	// State tracking
	pending := make(map[string]bool)
	for _, id := range req.ExpectedIDs {
		pending[id] = true
	}
	retryCounts := make(map[string]int)
	taskMap := make(map[string]*analyzer.Task)
	for i := range req.Tasks {
		taskMap[req.Tasks[i].TaskID] = &req.Tasks[i]
	}

	var mu sync.Mutex
	// redispatchFailed ends a task whose redispatch could not be published.
	// Every redispatch failure ends its task this way: a retry after an error
	// result and a re-send of a task whose result was lost.
	var resultChan chan analyzer.TaskResult
	redispatchFailed := func(ctx context.Context, t *analyzer.Task, err error) {
		c.logger.Error("redispatch failed", "task_id", t.TaskID, "error", err)
		mu.Lock()
		if !pending[t.TaskID] {
			// An earlier attempt's answer ended the task meanwhile; it
			// already has its one result.
			mu.Unlock()
			return
		}
		delete(pending, t.TaskID)
		mu.Unlock()
		c.taskFailed(ctx, req.Progress, FailureRedispatchFailed, t)
		resultChan <- analyzer.TaskResult{
			TaskID:   t.TaskID,
			TaskType: t.TaskType,
			Error:    fmt.Errorf("%w: redispatch failed: %w", ErrRetryExhausted, err),
		}
	}
	watch := &successWatch{}
	// failed wakes AwaitResults to check the no-success window on a
	// failure; one pending wake-up is enough.
	failed := make(chan struct{}, 1)
	resultChan = make(chan analyzer.TaskResult, len(req.ExpectedIDs))
	doneChan := make(chan struct{})

	// Subscribe to result subject with handler
	handler := func(handlerCtx context.Context, msg *natsbus.Message) error {
		// Every message on the result subject is a worker's result, and
		// was followed by a tick; the observer tells other work from the
		// excess of ticks.
		if req.Progress != nil {
			req.Progress.WorkerResult()
		}
		taskID := getHeader(msg.Headers, headerTaskID)
		if taskID == "" {
			c.logger.Warn("result message missing task ID", "subject", msg.Subject)
			return nil
		}

		mu.Lock()
		defer mu.Unlock()

		// Ignore unknown task IDs
		if !pending[taskID] {
			c.logger.Debug("ignoring result for unknown task", "task_id", taskID)
			return nil
		}

		// Extract error from headers
		errorMsg := getHeader(msg.Headers, "X-Error")
		var taskErr error
		var reason FailureReason
		if errorMsg != "" {
			c.logger.Error("task error received",
				"task_id", taskID,
				"raw_error", errorMsg,
			)
			reason, taskErr = classifyResult(errorMsg)
		}

		// Deserialize result payload
		var resultPayload proto.Message
		if len(msg.Data) > 0 && taskErr == nil {
			s := &structpb.Struct{}
			if err := proto.Unmarshal(msg.Data, s); err != nil {
				c.logger.Error("failed to unmarshal result", "task_id", taskID, "error", err)
				reason, taskErr = FailureInvalidResult, ErrTaskFailed
			} else {
				resultPayload = s
			}
		}

		// Handle error results with retry
		if taskErr != nil {
			// An error from an attempt older than the one in flight (a late
			// answer to an attempt re-sent as lost) says nothing about the
			// current attempt, which may still succeed: ignore it. A success
			// of any attempt completes the task. The attempt is the task's
			// X-Retry-Count, which the worker echoes; a result without it (or
			// not a number) counts as current.
			if attempt, err := strconv.Atoi(getHeader(msg.Headers, headerRetryCount)); err == nil && attempt < retryCounts[taskID] {
				c.logger.Debug("ignoring error result of an earlier attempt", "task_id", taskID,
					"attempt", attempt, "current_attempt", retryCounts[taskID])
				return nil
			}
			now := time.Now()
			// A failure more than the idle Timeout after the previous one
			// ends a starvation: the run before it no longer counts, and
			// the window restarts here.
			if watch.failures > 0 && now.Sub(watch.lastFailure) > req.Timeout {
				watch.failures = 0
			}
			if watch.failures == 0 {
				watch.firstFailure = now
			}
			watch.failures++
			watch.lastFailure = now
			watch.lastErr = taskErr
			select {
			case failed <- struct{}{}:
			default:
			}
			retryCount := retryCounts[taskID]
			cause, retryable := retryCause(taskErr, req.RetryOnTimeout)
			if retryCount < req.MaxRetries && retryable {
				// Retry: redispatch and keep in pending
				// The handler context comes from the NATS client and never
				// carries a tenant, but the dispatcher requires one. Use the
				// tenant this collection was prepared for (the same one that
				// built the result subject), not a message header.
				// The error branch is unreachable: tenantID was validated when the result subject was built.
				redispatchCtx, err := tenant.WithTenant(handlerCtx, tenantID)
				if err != nil {
					return fmt.Errorf("redispatch task %s: %w", taskID, err)
				}

				retryCounts[taskID] = retryCount + 1

				if c.retriedCounter != nil {
					c.retriedCounter.Add(handlerCtx, 1, metric.WithAttributes(attribute.String("cause", cause)))
				}
				if req.Progress != nil {
					req.Progress.TaskRetried()
				}

				// Get the original task for redispatch
				task := taskMap[taskID]
				if task == nil {
					c.logger.Error("missing original task for redispatch", "task_id", taskID)
					delete(pending, taskID)
					c.taskFailed(handlerCtx, req.Progress, FailureRedispatchFailed, nil)
					resultChan <- analyzer.TaskResult{
						TaskID:   taskID,
						TaskType: string(req.TaskType),
						Error:    fmt.Errorf("%w: missing original task", ErrRetryExhausted),
					}
					return nil
				}

				// Compute backoff and schedule redispatch
				backoff := computeBackoff(retryCount, req.Backoff)
				go func(t *analyzer.Task, retry int, delay time.Duration) {
					timer := time.NewTimer(delay)
					defer timer.Stop()

					select {
					case <-timer.C:
						redispatchMu.Lock()
						defer redispatchMu.Unlock()
						select {
						case <-released:
							// The collection ended while the timer fired.
							return
						default:
						}
						if err := req.Dispatcher.Redispatch(redispatchCtx, *t, req.TaskType, req.JobID, collectionID, retry+1); err != nil {
							redispatchFailed(redispatchCtx, t, err)
						}
					case <-ctx.Done():
						return
					case <-released:
						// The collection ended; nobody awaits this retry.
						return
					}
				}(task, retryCount, backoff)

				return nil
			}

			// Retries exhausted
			c.taskFailed(handlerCtx, req.Progress, reason, taskMap[taskID])

			delete(pending, taskID)
			var finalErr error
			switch {
			case retryable:
				finalErr = fmt.Errorf("%w: %w", ErrRetryExhausted, taskErr)
			case cause == causeTimeout:
				finalErr = fmt.Errorf("task timed out at the LLM gateway and was not re-sent, because the provider may already have billed it. "+
					"Set analysis.engine.retry_on_timeout: true to re-send timed-out calls: %w", taskErr)
			default:
				finalErr = taskErr
			}
			resultChan <- analyzer.TaskResult{
				TaskID:   taskID,
				TaskType: string(req.TaskType),
				Error:    finalErr,
			}
			return nil
		}

		// Success
		*watch = successWatch{lastSuccess: time.Now()}
		if c.completeCounter != nil {
			c.completeCounter.Add(handlerCtx, 1)
		}
		if req.Progress != nil {
			req.Progress.TaskSucceeded()
		}

		delete(pending, taskID)
		resultChan <- analyzer.TaskResult{
			TaskID:   taskID,
			TaskType: string(req.TaskType),
			Result:   resultPayload,
		}
		return nil
	}

	sub, err := c.bus.Subscribe(ctx, subject, handler)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("prepare collect: subscribing to %s: %w", subject, err)
	}

	// Ticks come from every worker in the pool, for any tenant, job or
	// daemon. A pending tick is enough to reset the idle timer, so a full
	// buffer drops the tick instead of blocking the NATS callback.
	progress := make(chan struct{}, 1)
	progressSub, err := c.bus.SubscribeWorkerProgress(ctx, func() {
		if req.Progress != nil {
			req.Progress.WorkerTick()
		}
		select {
		case progress <- struct{}{}:
		default:
		}
	})
	if err != nil {
		if unsubErr := sub.Unsubscribe(); unsubErr != nil {
			c.logger.Warn("failed to unsubscribe", "subject", subject, "error", unsubErr)
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("prepare collect: subscribing to worker progress: %w", err)
	}

	span.SetStatus(codes.Ok, "subscription established")

	return &CollectionHandle{
		sub:          sub,
		progressSub:  progressSub,
		progress:     progress,
		resultChan:   resultChan,
		doneChan:     doneChan,
		pending:      pending,
		mu:           &mu,
		watch:        watch,
		failed:       failed,
		subject:      subject,
		Req:          req,
		CollectionID: collectionID,
		released:     released,
		redispatchMu: redispatchMu,
		retryCounts:  retryCounts,
		taskMap:      taskMap,

		redispatchFailed: redispatchFailed,
		publishAbandon: func(ctx context.Context) {
			c.publishAbandon(ctx, tenantID, abandonSubject, req)
		},
	}, nil
}

// abandonPublishTimeout bounds an abandon publish, which outlives the
// collection's cancelled context, so a stuck NATS connection cannot hold up
// the stage's return or a shutdown waiting for it. It matches the bound on the
// pipeline's other final-state writes.
const abandonPublishTimeout = 30 * time.Second

// publishAbandon publishes the abandon control message for one collection.
// It runs as the collection ends, often because ctx was cancelled (a
// cancelled job), so it publishes on a context that keeps ctx's values and
// trace but not its cancellation, for at most abandonPublishTimeout, scoped
// to the collection's tenant. A failure is logged and counted here and never
// returned: the stage already has its own error, and a lost abandon only lets
// the workers finish tasks whose results nobody reads, which is what happened
// before abandons existed.
func (c *NATSCollector) publishAbandon(ctx context.Context, tenantID, subject string, req CollectRequest) {
	outcome := "published"
	// The error branch is unreachable: tenantID was validated when the
	// result subject was built.
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonPublishTimeout)
	defer cancel()
	pubCtx, err := tenant.WithTenant(pubCtx, tenantID)
	if err == nil {
		err = c.bus.Publish(pubCtx, subject, nil)
	}
	if err != nil {
		outcome = "publish_failed"
		c.logger.Warn("failed to publish collection abandon; workers will still run this collection's queued LLM tasks "+
			"and their results will be discarded. Check the NATS connection",
			"job_id", req.JobID, "task_type", string(req.TaskType), "subject", subject, "error", err)
	}
	if c.abandonCounter != nil {
		c.abandonCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("task_type", string(req.TaskType)),
			attribute.String("outcome", outcome),
		))
	}
}

// AwaitResults waits for all expected results using a previously prepared collection handle.
// Call this AFTER dispatching tasks.
func (c *NATSCollector) AwaitResults(ctx context.Context, handle *CollectionHandle) ([]analyzer.TaskResult, error) {
	start := time.Now()
	ctx, span := telemetry.StartSpan(c.tracer, ctx, "analysis.AwaitResults")
	defer span.End()

	span.SetAttributes(
		attribute.Int("task.count", len(handle.Req.ExpectedIDs)),
	)

	// complete is set only when every expected result arrived; any other
	// return leaves tasks the workers would still run for nobody, and so does
	// a completion after a re-send of a lost task, whose other copy may still
	// be queued.
	complete := false
	// Release before abandon: release stops every retry, so no task of
	// this collection is published after its abandon.
	defer func() {
		if err := handle.release(); err != nil {
			c.logger.Warn("failed to release collection subscriptions", "job_id", handle.Req.JobID, "error", err)
		}
		if !complete || handle.resent {
			handle.abandon(ctx)
		}
	}()

	results := make([]analyzer.TaskResult, 0, len(handle.Req.ExpectedIDs))

	// Collection loop monitor
	// Timeout bounds the time the whole worker pool is silent, not the batch
	// and not this collection alone: a catalog's pair analyzers dispatch
	// thousands of LLM tasks that a healthy pool completes over hours, and
	// concurrent stages, jobs and daemons share that pool, so this
	// collection may get no result of its own while the pool works through
	// another's queue. Its own results and any worker progress tick reset
	// the timer; a stalled pool still fails the stage once both stop.
	idle := time.NewTimer(handle.Req.Timeout)
	defer idle.Stop()
	// StageTimeout caps the whole collection and nothing resets it: ticks
	// from other stages, jobs or tenants keep the idle timer alive, so this
	// is what fails a stage whose task was lost.
	stageCap := time.NewTimer(handle.Req.StageTimeout)
	defer stageCap.Stop()
	// noSuccess fails a collection whose tasks keep failing: their error
	// results and the ticks they cause keep the idle timer alive, so
	// without it a stage whose every LLM call fails runs until the stage
	// cap. Only this collection's own successes reset it, never ticks or
	// another collection's results: the question is whether this stage's
	// model calls work, not whether the pool is alive. See checkNoSuccess
	// for when it trips. A handle built by a test Collector has no watch,
	// and so no no-success check.
	var noSuccess *time.Timer
	var noSuccessC <-chan time.Time
	if handle.watch != nil {
		noSuccess = time.NewTimer(handle.Req.SuccessTimeout)
		defer noSuccess.Stop()
		noSuccessC = noSuccess.C
	}
	stopMonitor := make(chan struct{})
	defer close(stopMonitor)

	go func() {
		for {
			handle.mu.Lock()
			remaining := len(handle.pending)
			handle.mu.Unlock()

			if remaining == 0 {
				close(handle.doneChan)
				return
			}

			select {
			case <-ctx.Done():
				return
			case <-handle.doneChan:
				return
			case <-stopMonitor:
				return
			default:
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()

	for {
		var nse *NoSuccessError
		select {
		case <-ctx.Done():
			span.RecordError(ctx.Err())
			span.SetStatus(codes.Error, "context cancelled")
			return results, fmt.Errorf("await results: %w", ctx.Err())

		case <-idle.C:
			resent, exhausted := c.resendLost(ctx, handle)
			if resent {
				idle.Reset(handle.Req.Timeout)
				continue
			}
			span.RecordError(ErrTaskTimeout)
			span.SetStatus(codes.Error, "timeout")

			// Record metrics
			span.SetAttributes(
				attribute.Int("completed", len(results)),
				attribute.Int("failed", len(handle.Req.ExpectedIDs)-len(results)),
			)
			if c.collectLatency != nil {
				c.collectLatency.Record(ctx, float64(time.Since(start).Milliseconds()))
			}

			spent := ""
			if exhausted {
				spent = fmt.Sprintf(", and a task still unanswered has used all analysis.engine.max_retries (%d) re-sends", handle.Req.MaxRetries)
			}
			return results, fmt.Errorf("await results for job %s: no task result or worker progress for %s, %d of %d tasks complete%s; check that LLM workers are running, or raise analysis.engine.task_timeout if a single task takes longer than this: %w",
				handle.Req.JobID, handle.Req.Timeout, len(results), len(handle.Req.ExpectedIDs), spent, ErrTaskTimeout)

		case <-stageCap.C:
			span.RecordError(ErrStageTimeout)
			span.SetStatus(codes.Error, "stage timeout")
			span.SetAttributes(
				attribute.Int("completed", len(results)),
				attribute.Int("failed", len(handle.Req.ExpectedIDs)-len(results)),
			)
			if c.collectLatency != nil {
				c.collectLatency.Record(ctx, float64(time.Since(start).Milliseconds()))
			}

			return results, fmt.Errorf("await results for job %s: stage ran longer than pipeline.stage_timeout (%s), %d of %d tasks complete; a task may have been lost, so rerun the job, or raise pipeline.stage_timeout if the catalog legitimately needs longer: %w",
				handle.Req.JobID, handle.Req.StageTimeout, len(results), len(handle.Req.ExpectedIDs), ErrStageTimeout)

		case <-noSuccessC:
			nse = checkNoSuccess(handle, noSuccess)

		case <-handle.failed:
			if noSuccess != nil {
				nse = checkNoSuccess(handle, noSuccess)
			}

		case result := <-handle.resultChan:
			results = append(results, result)
			idle.Reset(handle.Req.Timeout)

		case <-handle.progress:
			idle.Reset(handle.Req.Timeout)

		case <-handle.doneChan:
			// Drain any remaining results from the channel
		draining:
			for {
				select {
				case r := <-handle.resultChan:
					results = append(results, r)
				default:
					break draining
				}
			}

			// All results collected
			span.SetAttributes(
				attribute.Int("completed", len(results)),
			)
			span.SetStatus(codes.Ok, "")

			if c.collectLatency != nil {
				c.collectLatency.Record(ctx, float64(time.Since(start).Milliseconds()))
			}

			complete = true
			return results, nil
		}

		if nse != nil {
			// The handler pushes a result under the lock checkNoSuccess
			// read the watch under, so every failure it counted is queued:
			// return them all, so the caller sees the last error's result
			// (a truncated answer, say) and stores the results paid for.
			for len(handle.resultChan) > 0 {
				results = append(results, <-handle.resultChan)
			}
			span.RecordError(ErrNoSuccessfulResult)
			span.SetStatus(codes.Error, "no successful result")
			span.SetAttributes(
				attribute.Int("completed", len(results)),
				attribute.Int("failed", len(handle.Req.ExpectedIDs)-len(results)),
				attribute.Int("failures_since_success", nse.Failures),
			)
			if c.collectLatency != nil {
				c.collectLatency.Record(ctx, float64(time.Since(start).Milliseconds()))
			}
			if c.noSuccessCounter != nil {
				c.noSuccessCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("task_type", string(handle.Req.TaskType))))
			}
			return results, nse
		}
	}
}

// checkNoSuccess runs when the no-success timer fires or a failed result
// arrives, and returns the collection's NoSuccessError once it must fail:
// no success for SuccessTimeout since the first failure after the last
// success (or after the start), and the latest failure arrived within the
// idle Timeout (analysis.engine.task_timeout), so failures are still
// arriving. A collection whose own results stopped is starved behind
// another's queue or silent; that is the idle timeout's and the stage cap's
// to judge, so the timer is stopped. Its next failure, more than Timeout
// after the previous one, restarts the window (the handler resets the run),
// so it trips only after a full window of failures arriving again.
// Otherwise it re-arms timer for when the window could next end. It
// returns nil once every result is in, so doneChan completes the
// collection instead of racing it.
func checkNoSuccess(handle *CollectionHandle, timer *time.Timer) *NoSuccessError {
	handle.mu.Lock()
	w := *handle.watch
	remaining := len(handle.pending)
	handle.mu.Unlock()
	window := handle.Req.SuccessTimeout
	if remaining == 0 {
		return nil
	}
	if w.failures == 0 {
		timer.Reset(window)
		return nil
	}
	if left := window - time.Since(w.firstFailure); left > 0 {
		timer.Reset(left)
		return nil
	}
	if time.Since(w.lastFailure) > handle.Req.Timeout {
		timer.Stop()
		return nil
	}
	return &NoSuccessError{
		JobID: handle.Req.JobID, Window: window, Failures: w.failures,
		LastSuccess: w.lastSuccess, LastError: w.lastErr,
	}
}

// resendLost runs when the idle timer fires: for Timeout
// (analysis.engine.task_timeout) the collection got no result and the whole
// worker pool sent no progress tick, so no worker is running or queueing a
// task (a task's LLM call, llm.timeout × (llm.max_retries + 1), must finish
// within task_timeout). Every task still pending then had its result lost,
// most likely a core NATS message dropped in transit, or its work message
// lost before a worker took it. resendLost re-sends each of them as one more
// attempt from the per-task retry budget (analysis.engine.max_retries),
// counted as a retry with cause lost_result, and reports resent true so the
// collection keeps waiting. It re-sends nothing and reports exhausted true
// when any pending task has used its budget, so the collection fails with
// the idle-timeout error; with a budget of 0, or on a handle built by a test
// Collector, it re-sends nothing and reports neither. A re-sent task whose
// redispatch cannot be published fails like any failed redispatch.
//
// A lost result's LLM call was made, but its answer never reached the
// collector, so it is not in the result cache: each re-send costs one more
// LLM call. When the pool was only silent (a single task running longer than
// task_timeout), the original may still answer; the first answer counts and
// the other is ignored, and handle.resent makes AwaitResults abandon the
// collection so a copy still queued is dropped instead of run.
func (c *NATSCollector) resendLost(ctx context.Context, handle *CollectionHandle) (resent, exhausted bool) {
	if handle.retryCounts == nil || handle.Req.MaxRetries <= 0 {
		return false, false
	}
	handle.mu.Lock()
	lost := make([]*analyzer.Task, 0, len(handle.pending))
	for id := range handle.pending {
		task := handle.taskMap[id]
		if task == nil {
			handle.mu.Unlock()
			return false, false
		}
		if handle.retryCounts[id] >= handle.Req.MaxRetries {
			handle.mu.Unlock()
			return false, true
		}
		lost = append(lost, task)
	}
	// Raise the attempt before the re-send goes out, so a late error of
	// the lost attempt is recognised as stale.
	attempts := make([]int, len(lost))
	for i, t := range lost {
		handle.retryCounts[t.TaskID]++
		attempts[i] = handle.retryCounts[t.TaskID]
	}
	handle.mu.Unlock()
	if len(lost) == 0 {
		// Every result arrived as the timer fired; doneChan ends the wait.
		return true, false
	}

	handle.resent = true
	for i, t := range lost {
		if c.retriedCounter != nil {
			c.retriedCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("cause", causeLostResult)))
		}
		if handle.Req.Progress != nil {
			handle.Req.Progress.TaskRetried()
		}
		c.logger.Warn("re-sending a task whose result never arrived: the whole worker pool was silent for analysis.engine.task_timeout, "+
			"so its result or work message was lost in transit; the re-send uses one of the task's analysis.engine.max_retries attempts and one more LLM call",
			"task_id", t.TaskID, "task_type", string(handle.Req.TaskType), "job_id", handle.Req.JobID,
			"attempt", attempts[i], "max_retries", handle.Req.MaxRetries)
		if err := handle.Req.Dispatcher.Redispatch(ctx, *t, handle.Req.TaskType, handle.Req.JobID, handle.CollectionID, attempts[i]); err != nil {
			handle.redispatchFailed(ctx, t, err)
		}
	}
	return true, false
}

// successWatch is a collection's run of failed task results since its last
// success, which the no-success window measures. CollectionHandle.mu guards
// it.
type successWatch struct {
	// lastSuccess is when the last successful result arrived; zero before
	// the first.
	lastSuccess time.Time
	// firstFailure is when the first failure after lastSuccess arrived;
	// zero while failures is 0.
	firstFailure time.Time
	// lastFailure is when the latest failure arrived.
	lastFailure time.Time
	failures    int
	lastErr     error
}

// getHeader extracts the first value of a header, or empty string if not present.
func getHeader(headers map[string][]string, key string) string {
	vals := headers[key]
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// Fixed error categories shared by classifyResult (task errors) and
// stageErrorCategory (stage events); ErrTaskInvalid and ErrTaskFailed name
// the other two. Never built from a worker's or provider's text.
const (
	categoryTimeout         = "task_timeout"
	categoryRateLimited     = "task_rate_limited"
	categoryOutputTruncated = "task_output_truncated"
	categoryAuditFailed     = "task_audit_failed"
	categoryTenantMismatch  = "task_tenant_mismatch"
)

// classifyResult maps a worker's X-Error code, untrusted text from the bus,
// to the task's FailureReason should it fail for good and the collector's
// error category. It matches the code exactly (an allowlist) and never
// carries the worker's text into either (CWE-209): an unknown code is
// ErrTaskFailed and FailureOther. The returned error wraps the sentinel
// retryCause classifies on.
func classifyResult(code string) (FailureReason, error) {
	switch code {
	case natsbus.ResultErrorOutputTruncated:
		return FailureOutputTruncated, fmt.Errorf("%s: %w", categoryOutputTruncated, llmclient.ErrOutputTruncated)
	case natsbus.ResultErrorTimeout:
		return FailureTimeout, fmt.Errorf("%s: %w", categoryTimeout, llmclient.ErrTimeout)
	case natsbus.ResultErrorRateLimited:
		return FailureRateLimited, fmt.Errorf("%s: %w", categoryRateLimited, llmclient.ErrRateLimitExceeded)
	case natsbus.ResultErrorAuditFailed:
		return FailureAuditFailed, fmt.Errorf("%s: %w", categoryAuditFailed, llmclient.ErrAuditFailed)
	case natsbus.ResultErrorInvalidPayload:
		return FailureInvalidPayload, ErrTaskInvalid
	case natsbus.ResultErrorTenantMismatch:
		return FailureTenantMismatch, ErrTenantMismatch
	case natsbus.ResultErrorLLMError:
		// An unclassified failure for retries and the error category;
		// named only as the task's reason.
		return FailureLLMError, ErrTaskFailed
	default:
		return FailureOther, ErrTaskFailed
	}
}

// taskFailed records a task's final failure: analysis.tasks.failed by reason
// and model, and the collection's progress observer, when it has one. task
// is nil when the collection does not hold it; its model is then "".
func (c *NATSCollector) taskFailed(ctx context.Context, progress ProgressObserver, reason FailureReason, task *analyzer.Task) {
	model := failureModel(task)
	if c.failedCounter != nil {
		c.failedCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("reason", string(reason)),
			attribute.String("model", model),
		))
	}
	if progress != nil {
		progress.TaskFailed(reason, model)
	}
}

// Values of the cause attribute on analysis.tasks.retried.
const (
	causeTimeout   = "timeout"
	causeRateLimit = "rate_limit"
	causeOther     = "other"
	// causeLostResult is a re-send of a task whose result never arrived
	// (see resendLost).
	causeLostResult = "lost_result"
)

// retryCause names why a task failed and whether it may be re-sent. A new
// non-retryable cause is a new case in the first switch.
//
// Not retried: a truncated answer, an invalid payload and a tenant mismatch,
// which fail the same way every time, an audit failure (the call was made and probably
// billed, with no record), and a timeout unless retryOnTimeout, since the
// provider may already have billed it. A rate limit and any other failure
// are retried (the caller bounds them by max_retries and backs off).
func retryCause(err error, retryOnTimeout bool) (cause string, retry bool) {
	switch {
	case errors.Is(err, llmclient.ErrAuditFailed):
		return causeOther, false
	case errors.Is(err, llmclient.ErrOutputTruncated):
		return causeOther, false
	case errors.Is(err, ErrTaskInvalid), errors.Is(err, ErrTenantMismatch):
		return causeOther, false
	case errors.Is(err, llmclient.ErrTimeout):
		return causeTimeout, retryOnTimeout
	case errors.Is(err, llmclient.ErrRateLimitExceeded):
		return causeRateLimit, true
	default:
		return causeOther, true
	}
}

// Compile-time interface check.
var _ Collector = (*NATSCollector)(nil)
