package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

const (
	headerTaskID     = "X-Task-Id"
	headerTaskType   = "X-Task-Type"
	headerJobID      = "X-Job-Id"
	headerRetryCount = "X-Retry-Count"
	headerError      = "X-Error"
	// headerCollectionID names the analysis collection a task belongs to;
	// see natsbus.AbandonedCollection.
	headerCollectionID = "X-Collection-Id"
)

func (w *Worker) handleMessage(ctx context.Context, msg *natsbus.Message) error {
	start := time.Now()

	taskID := getHeader(msg.Headers, headerTaskID)
	taskType := getHeader(msg.Headers, headerTaskType)
	jobID := getHeader(msg.Headers, headerJobID)
	retryCount, _ := strconv.Atoi(getHeader(msg.Headers, headerRetryCount))
	tenantID := msg.Metadata.TenantID

	// Use a sentinel for metrics emitted before taskType is validated — this
	// keeps error counters routable in dashboards even on malformed messages.
	metricTaskType := taskType
	if metricTaskType == "" {
		metricTaskType = "unknown"
	}

	if tenantID == "" {
		w.logger.Error("message missing tenant ID: the " + natsbus.HeaderTenantID +
			" header is empty, so the task was discarded. Publish the task with an " +
			natsbus.HeaderTenantID + " header holding a tenant ID of " + tenant.IDRule)
		w.recordError(ctx, metricTaskType, "missing_tenant")
		return nil
	}

	ctx, err := tenant.WithTenant(ctx, tenantID)
	if err != nil {
		// err already states tenant.IDRule (see tenant.ValidateTenantID).
		w.logger.Error("invalid tenant ID: the task was discarded. Republish it with a valid "+
			natsbus.HeaderTenantID+" header",
			"error", err,
		)
		w.recordError(ctx, metricTaskType, "invalid_tenant")
		return nil
	}

	// The subject is the only tenant claim NATS publish permissions scope;
	// the provenance header is set by the publisher. A task is trusted only
	// when the two agree. Without a parsable subject there is no tenant to
	// answer on, so the message is dropped.
	subjectParts, err := natsbus.ParseWorkSubject(msg.Subject)
	if err != nil {
		w.logger.Error("work message subject is not a work subject: the task was discarded. "+
			"Publish tasks with natsbus.WorkSubject",
			"error", err,
		)
		w.recordError(ctx, metricTaskType, "invalid_message")
		return nil
	}
	if subjectParts.TenantID != tenantID {
		w.rejectTenantMismatch(ctx, subjectParts, tenantID, taskID, retryCount)
		return nil
	}

	ctx, span := telemetry.StartSpan(w.tracer, ctx, "worker.ExecuteTask")
	defer span.End()

	span.SetAttributes(
		attribute.String("task.id", taskID),
		attribute.String("task.type", taskType),
		attribute.String("job.id", jobID),
		attribute.String("tenant.id", tenantID),
		attribute.Int("retry.count", retryCount),
	)

	if taskID == "" || taskType == "" {
		w.recordError(ctx, taskType, "invalid_message")
		span.RecordError(ErrInvalidMessage)
		span.SetStatus(codes.Error, "missing required headers")
		if jobID != "" && tenantID != "" {
			w.publishErrorResult(ctx, tenantID, natsbus.TaskType(taskType), jobID, taskID, retryCount, "invalid_message")
		}
		return nil
	}

	if w.dropAbandoned(ctx, span, tenantID, taskType, jobID, taskID, getHeader(msg.Headers, headerCollectionID)) {
		return nil
	}

	w.logger.Debug("processing task",
		"task_id", taskID,
		"task_type", taskType,
		"job_id", jobID,
		"tenant_id", tenantID,
	)

	payload := &structpb.Struct{}
	if unmarshalErr := proto.Unmarshal(msg.Data, payload); unmarshalErr != nil {
		w.logger.Error("failed to unmarshal payload",
			slog.String("task_id", taskID),
			slog.String("error", unmarshalErr.Error()),
		)
		w.handleTaskError(ctx, span, tenantID, natsbus.TaskType(taskType), jobID, taskID, retryCount,
			ErrInvalidPayload, "invalid_payload")
		return nil
	}

	var resultPayload *structpb.Struct
	var taskErr error

	switch natsbus.TaskType(taskType) {
	case natsbus.TaskClassify, natsbus.TaskRelate, natsbus.TaskRequires, natsbus.TaskArtifacts, natsbus.TaskCritique:
		resultPayload, taskErr = w.handleCompletion(ctx, payload, tenantID, jobID)
	case natsbus.TaskEmbed:
		resultPayload, taskErr = w.handleEmbedding(ctx, payload, tenantID, jobID)
	default:
		// Rune-safe truncation to avoid splitting multi-byte UTF-8 sequences.
		runes := []rune(taskType)
		truncated := taskType
		if len(runes) > 64 {
			truncated = string(runes[:64])
		}
		w.handleTaskError(ctx, span, tenantID, natsbus.TaskType(taskType), jobID, taskID, retryCount,
			fmt.Errorf("%w: %s", ErrUnsupportedTaskType, truncated), "unsupported_task_type")
		return nil
	}

	if taskErr != nil {
		w.handleTaskError(ctx, span, tenantID, natsbus.TaskType(taskType), jobID, taskID, retryCount, taskErr, errorCategory(taskErr))
		return nil
	}

	// Record telemetry before publishing the result. The task processing
	// is complete at this point; publishing is delivery, not work. Ending
	// the span before publish ensures consumers that observe the result
	// also observe a completed span and recorded metrics (the deferred
	// span.End above becomes a safe no-op).
	duration := float64(time.Since(start).Milliseconds())
	span.SetStatus(codes.Ok, "")
	w.recordSuccess(ctx, taskType, duration)
	span.End()

	if err := w.publishResult(ctx, tenantID, natsbus.TaskType(taskType), jobID, taskID, retryCount, resultPayload); err != nil {
		w.logger.Error("failed to publish result; its stage re-sends the task once the worker pool has been silent for analysis.engine.task_timeout",
			"task_id", taskID,
			"error", err,
		)
		w.recordError(ctx, taskType, "publish_error")
		return nil
	}
	w.publishProgress(ctx, taskType)

	return nil
}

// publishProgress publishes the tenant-free worker progress tick that tells
// every waiting collection the pool is alive. It runs only after a result
// was published. A failed tick never fails the task, whose result is already
// out: it is logged and counted.
func (w *Worker) publishProgress(ctx context.Context, taskType string) {
	if err := w.bus.PublishWorkerProgress(ctx); err != nil {
		w.logger.Warn("failed to publish worker progress; the task result was published, but collections "+
			"waiting on this pool can hit analysis.engine.task_timeout while it is busy. Check this worker's NATS connection",
			"error", err,
		)
		w.recordError(ctx, taskType, "progress_publish_error")
	}
}

func (w *Worker) handleCompletion(ctx context.Context, payload *structpb.Struct, tenantID, jobID string) (*structpb.Struct, error) {
	req, err := extractCompletionRequest(payload, tenantID, jobID)
	if err != nil {
		return nil, err
	}

	tenantCfg := w.cfg.LLM.ForTenant(tenantID)
	if req.Model == "" {
		req.Model = tenantCfg.DefaultModel
	}

	llmStart := time.Now()
	resp, err := w.llm.Complete(ctx, req)
	llmDuration := float64(time.Since(llmStart).Milliseconds())
	if w.llmLatency != nil {
		w.llmLatency.Record(ctx, llmDuration, metric.WithAttributes(
			attribute.String("task_type", "completion"),
			attribute.String("model", req.Model),
		))
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLLMCall, err)
	}
	// An empty answer cut off at max_tokens would parse as nothing and be
	// dropped by the analyzer; report it so the stage can say why.
	if err := llmclient.CheckAnswered(req, resp); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLLMCall, err)
	}

	return buildCompletionResult(resp)
}

func (w *Worker) handleEmbedding(ctx context.Context, payload *structpb.Struct, tenantID, jobID string) (*structpb.Struct, error) {
	req, err := extractEmbeddingRequest(payload, tenantID, jobID)
	if err != nil {
		return nil, err
	}

	tenantCfg := w.cfg.LLM.ForTenant(tenantID)
	if req.Model == "" {
		req.Model = tenantCfg.EmbeddingModel
	}

	llmStart := time.Now()
	resp, err := w.llm.Embed(ctx, req)
	llmDuration := float64(time.Since(llmStart).Milliseconds())
	if w.llmLatency != nil {
		w.llmLatency.Record(ctx, llmDuration, metric.WithAttributes(
			attribute.String("task_type", "embedding"),
			attribute.String("model", req.Model),
		))
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLLMCall, err)
	}

	return buildEmbeddingResult(resp)
}

func (w *Worker) publishResult(ctx context.Context, tenantID string, taskType natsbus.TaskType, jobID, taskID string, retryCount int, payload *structpb.Struct) error {
	subject, err := natsbus.ResultSubject(tenantID, taskType, jobID)
	if err != nil {
		return fmt.Errorf("building result subject: %w", err)
	}

	data, err := proto.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling result: %w", err)
	}

	headers := map[string][]string{
		headerTaskID:     {taskID},
		headerRetryCount: {strconv.Itoa(retryCount)},
	}

	return w.deliverResult(ctx, subject, data, headers, taskID)
}

// deliverResult publishes a task's result and waits for the NATS server to
// confirm it received it (nats.publish_ack_timeout). A result that went out
// but was not confirmed (the connection broke, or the server stalled) is
// published once more: the collector ignores a duplicate, while a lost
// result leaves its stage waiting until analysis.engine.task_timeout before
// it re-sends the task. The headers echo the task's attempt
// (headerRetryCount), so the collector can tell this answer from one to a
// later attempt. It returns the last publish's error.
func (w *Worker) deliverResult(ctx context.Context, subject string, data []byte, headers map[string][]string, taskID string) error {
	err := w.bus.PublishConfirmed(ctx, subject, data, headers)
	// ErrPublishFailed with ErrNotConfirmed means nothing was sent (a
	// misconfigured timeout); publishing again would fail the same way.
	if !errors.Is(err, natsbus.ErrNotConfirmed) || errors.Is(err, natsbus.ErrPublishFailed) {
		return err
	}
	w.logger.Warn("the NATS server did not confirm a task result; publishing it again",
		"task_id", taskID, "subject", subject, "error", err)
	return w.bus.PublishConfirmed(ctx, subject, data, headers)
}

func (w *Worker) publishErrorResult(ctx context.Context, tenantID string, taskType natsbus.TaskType, jobID, taskID string, retryCount int, errorMsg string) {
	subject, err := natsbus.ResultSubject(tenantID, taskType, jobID)
	if err != nil {
		w.logger.Error("failed to build error result subject",
			"tenant_id", tenantID,
			"error", err,
		)
		return
	}

	headers := map[string][]string{
		headerTaskID:     {taskID},
		headerRetryCount: {strconv.Itoa(retryCount)},
		headerError:      {errorMsg},
	}

	if err := w.deliverResult(ctx, subject, nil, headers, taskID); err != nil {
		w.logger.Error("failed to publish error result; its stage re-sends the task once the worker pool has been silent for analysis.engine.task_timeout",
			"task_id", taskID,
			"error", err,
		)
		w.recordError(ctx, string(taskType), "publish_error")
		return
	}
	w.publishProgress(ctx, string(taskType))
}

// rejectTenantMismatch refuses a task whose provenance tenant header
// (headerTenantID) differs from the tenant in its work subject: no LLM call,
// and an error result on the subject's tenant and job, which the collector
// that dispatched the task listens on. The header tenant is never used to
// route the result and is not echoed in it, so a forged header cannot
// address another tenant. The logs are operator-only, so both IDs are logged.
func (w *Worker) rejectTenantMismatch(ctx context.Context, subject natsbus.WorkSubjectParts, headerTenantID, taskID string, retryCount int) {
	w.logger.Error("task rejected: the "+natsbus.HeaderTenantID+" header tenant differs from the work subject's tenant. "+
		"Publish each task with an "+natsbus.HeaderTenantID+" header equal to the tenant in its subject",
		"task_id", taskID,
		"subject_tenant", subject.TenantID,
		"header_tenant", headerTenantID,
	)
	// Count under the subject's task type: the X-Task-Type header is as
	// forgeable as the tenant header.
	w.recordError(ctx, subject.TaskType, natsbus.ResultErrorTenantMismatch)
	// ctx carries the header tenant; the result must publish as the
	// subject's tenant, which was validated by ParseWorkSubject.
	subjectCtx, err := tenant.WithTenant(ctx, subject.TenantID)
	if err != nil {
		w.logger.Error("subject tenant rejected after parsing", "error", err)
		return
	}
	w.publishErrorResult(subjectCtx, subject.TenantID, natsbus.TaskType(subject.TaskType), subject.JobID, taskID, retryCount,
		natsbus.ResultErrorTenantMismatch)
}

func (w *Worker) handleTaskError(ctx context.Context, span trace.Span, tenantID string, taskType natsbus.TaskType, jobID, taskID string, retryCount int, err error, category string) {
	// Log only the sanitized category — not err.Error() — to prevent upstream
	// LLM API responses (which may include credentials or prompt fragments)
	// from leaking into structured logs shipped to SIEMs.
	w.logger.Error("task failed",
		slog.String("task_id", taskID),
		slog.String("task_type", string(taskType)),
		slog.String("error_category", category),
	)
	// RecordError captures the full error chain in the span's error event
	// (exported as a structured event, not the status description).
	span.RecordError(err)
	// SetStatus uses the sanitized category so that telemetry backends
	// (Jaeger, OTLP) do not receive raw upstream error messages.
	span.SetStatus(codes.Error, category)
	w.recordError(ctx, string(taskType), category)
	w.publishErrorResult(ctx, tenantID, taskType, jobID, taskID, retryCount, category)
}

func (w *Worker) recordSuccess(ctx context.Context, taskType string, durationMS float64) {
	if w.taskCounter != nil {
		w.taskCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("task_type", taskType),
			attribute.String("status", "success"),
		))
	}
	if w.taskDuration != nil {
		w.taskDuration.Record(ctx, durationMS, metric.WithAttributes(
			attribute.String("task_type", taskType),
		))
	}
}

func (w *Worker) recordError(ctx context.Context, taskType, category string) {
	if w.errorCounter != nil {
		w.errorCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String("task_type", taskType),
			attribute.String("error_category", category),
		))
	}
}

func errorCategory(err error) string {
	switch {
	// First: an unaudited call must never be retried, whatever else failed.
	case errors.Is(err, llmclient.ErrAuditFailed):
		return natsbus.ResultErrorAuditFailed
	case errors.Is(err, ErrInvalidPayload):
		return natsbus.ResultErrorInvalidPayload
	case errors.Is(err, llmclient.ErrOutputTruncated):
		return natsbus.ResultErrorOutputTruncated
	case errors.Is(err, llmclient.ErrTimeout):
		return natsbus.ResultErrorTimeout
	case errors.Is(err, llmclient.ErrRateLimitExceeded):
		return natsbus.ResultErrorRateLimited
	case errors.Is(err, ErrLLMCall):
		return natsbus.ResultErrorLLMError
	case errors.Is(err, ErrTenantConfig):
		return "tenant_config_error"
	default:
		return "unknown"
	}
}

func getHeader(headers map[string][]string, key string) string {
	vals := headers[key]
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}
