package analysis

import (
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/natsbus"
)

// FailureReason is why a task failed for good, after its retries. It is a
// closed set, defined here and nowhere else: stage progress stores it
// (job_stage_progress.failures), GetJob returns it
// (StageProgress.failures.reason) and `crosscodex run status` shows it.
// The worker codes keep the natsbus.ResultError* spelling the worker logs as
// error_category, so the log and the CLI agree. A value is never built from
// a worker's or provider's text.
type FailureReason string

const (
	// FailureTimeout: the LLM call timed out (natsbus.ResultErrorTimeout).
	FailureTimeout FailureReason = natsbus.ResultErrorTimeout
	// FailureOutputTruncated: the model gave no answer within max_tokens
	// (natsbus.ResultErrorOutputTruncated).
	FailureOutputTruncated FailureReason = natsbus.ResultErrorOutputTruncated
	// FailureRateLimited: the provider rate-limited the call past every
	// retry (natsbus.ResultErrorRateLimited).
	FailureRateLimited FailureReason = natsbus.ResultErrorRateLimited
	// FailureInvalidPayload: the worker refused the task's payload
	// (natsbus.ResultErrorInvalidPayload).
	FailureInvalidPayload FailureReason = natsbus.ResultErrorInvalidPayload
	// FailureAuditFailed: the call completed but its audit record was not
	// stored (natsbus.ResultErrorAuditFailed).
	FailureAuditFailed FailureReason = natsbus.ResultErrorAuditFailed
	// FailureTenantMismatch: the worker refused a task whose provenance
	// tenant differed from its subject's (natsbus.ResultErrorTenantMismatch).
	FailureTenantMismatch FailureReason = natsbus.ResultErrorTenantMismatch
	// FailureLLMError: the LLM call failed for a reason none of the codes
	// above names (natsbus.ResultErrorLLMError): a refused connection, an
	// HTTP error from the gateway or provider, an unusable response.
	FailureLLMError FailureReason = natsbus.ResultErrorLLMError
	// FailureInvalidResult: a worker answered without an error code, but its
	// result body could not be read.
	FailureInvalidResult FailureReason = "invalid_result"
	// FailureRedispatchFailed: the task needed another attempt (a retry
	// after an error, or a re-send of a lost result) that the collector could
	// not send: publishing it failed, or the collection did not hold the task.
	FailureRedispatchFailed FailureReason = "redispatch_failed"
	// FailureOther: any other worker error code, including the worker's
	// unclassified ones (tenant_config_error, invalid_message,
	// unsupported_task_type, unknown) and any value not listed here.
	FailureOther FailureReason = "other"
)

// failureReasons is the closed set, in a fixed order.
var failureReasons = []FailureReason{
	FailureTimeout, FailureOutputTruncated, FailureRateLimited, FailureInvalidPayload,
	FailureAuditFailed, FailureTenantMismatch, FailureLLMError, FailureInvalidResult, FailureRedispatchFailed, FailureOther,
}

// ParseFailureReason returns s as a FailureReason, and false when s is not a
// member of the closed set.
func ParseFailureReason(s string) (FailureReason, bool) {
	for _, r := range failureReasons {
		if string(r) == s {
			return r, true
		}
	}
	return "", false
}

// FailureKey is one cell of a stage's failure breakdown: a reason and the
// model the task was sent to, as its payload names it (the gateway alias).
// Model is "" for a task whose payload names none, which the worker sends to
// its default model (llm.default_model, or llm.embedding_model for an
// embedding).
type FailureKey struct {
	Reason FailureReason
	Model  string
}

// MaxFailureModelBytes bounds the model of a FailureKey, as pkg/cleaning
// bounds a panel alias in a stage record.
const MaxFailureModelBytes = 256

// failureModel returns the model t's payload names, bounded for storage:
// valid UTF-8 without NUL bytes (PostgreSQL JSONB cannot hold one), cut on a
// rune boundary at MaxFailureModelBytes. The model is a configured alias, but
// it is kept to what the store accepts whatever the payload holds. "" for a
// nil task or a payload that names none.
func failureModel(t *analyzer.Task) string {
	if t == nil {
		return ""
	}
	payload, ok := t.Payload.(*structpb.Struct)
	if !ok {
		return ""
	}
	m := strings.ToValidUTF8(strings.ReplaceAll(payload.GetFields()["model"].GetStringValue(), "\x00", ""), "\uFFFD")
	if len(m) <= MaxFailureModelBytes {
		return m
	}
	cut := MaxFailureModelBytes
	for cut > 0 && !utf8.RuneStart(m[cut]) {
		cut--
	}
	return m[:cut]
}
