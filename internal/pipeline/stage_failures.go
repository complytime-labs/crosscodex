package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/complytime-labs/crosscodex/internal/analysis"
)

// stageFailure is one element of job_stage_progress.failures. An array of
// objects, rather than an object keyed by reason and model, keeps the shape
// unambiguous for any model string.
type stageFailure struct {
	Reason string `json:"reason"`
	Model  string `json:"model"`
	Count  int    `json:"count"`
}

// storedStageFailure is stageFailure as read back: pointers tell a missing
// field from a zero one.
type storedStageFailure struct {
	Reason *string `json:"reason"`
	Model  *string `json:"model"`
	Count  *int    `json:"count"`
}

// checkStageFailures checks a failure breakdown against its contract (see
// ErrInvalidStageFailures) for a stage with failed failed tasks.
func checkStageFailures(failures map[analysis.FailureKey]int, failed int) error {
	sum := 0
	for k, n := range failures {
		if _, ok := analysis.ParseFailureReason(string(k.Reason)); !ok {
			return fmt.Errorf("%w: unknown reason %q", ErrInvalidStageFailures, k.Reason)
		}
		if len(k.Model) > analysis.MaxFailureModelBytes {
			return fmt.Errorf("%w: model longer than %d bytes", ErrInvalidStageFailures, analysis.MaxFailureModelBytes)
		}
		if strings.ContainsRune(k.Model, 0) || !utf8.ValidString(k.Model) {
			return fmt.Errorf("%w: model holding a NUL byte or invalid UTF-8", ErrInvalidStageFailures)
		}
		// Each count at most failed also keeps the sum from overflowing.
		if n <= 0 || n > failed {
			return fmt.Errorf("%w: count %d for reason %q, want a positive count at most tasks_failed (%d)",
				ErrInvalidStageFailures, n, k.Reason, failed)
		}
		sum += n
	}
	if sum != failed {
		return fmt.Errorf("%w: the counts sum to %d, but tasks_failed is %d", ErrInvalidStageFailures, sum, failed)
	}
	return nil
}

// sortedStageFailures returns failures in the order GetJob reports them:
// count descending, then reason, then model.
func sortedStageFailures(failures map[analysis.FailureKey]int) []stageFailure {
	out := make([]stageFailure, 0, len(failures))
	for k, n := range failures {
		out = append(out, stageFailure{Reason: string(k.Reason), Model: k.Model, Count: n})
	}
	slices.SortFunc(out, func(a, b stageFailure) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		if c := strings.Compare(a.Reason, b.Reason); c != 0 {
			return c
		}
		return strings.Compare(a.Model, b.Model)
	})
	return out
}

// encodeStageFailures checks a delta's breakdown and returns it as the JSON
// array for job_stage_progress.failures; none is "[]".
func encodeStageFailures(failures map[analysis.FailureKey]int, failed int) (string, error) {
	if err := checkStageFailures(failures, failed); err != nil {
		return "", err
	}
	b, err := json.Marshal(sortedStageFailures(failures))
	if err != nil {
		return "", fmt.Errorf("%w: encoding: %w", ErrInvalidStageFailures, err)
	}
	return string(b), nil
}

// decodeStageFailures parses a stored job_stage_progress.failures value of
// a stage with failed failed tasks, refusing anything that breaks the
// contract. An empty breakdown is nil.
func decodeStageFailures(raw []byte, failed int) (map[analysis.FailureKey]int, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var stored []storedStageFailure
	if err := dec.Decode(&stored); err != nil || stored == nil || dec.More() {
		return nil, fmt.Errorf(`%w: not a JSON array of {"reason", "model", "count"} objects`, ErrInvalidStageFailures)
	}
	var out map[analysis.FailureKey]int
	for _, e := range stored {
		if e.Reason == nil || e.Model == nil || e.Count == nil {
			return nil, fmt.Errorf("%w: an element lacks one of reason, model and count", ErrInvalidStageFailures)
		}
		key := analysis.FailureKey{Reason: analysis.FailureReason(*e.Reason), Model: *e.Model}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%w: reason %q and one model listed twice", ErrInvalidStageFailures, *e.Reason)
		}
		if out == nil {
			out = make(map[analysis.FailureKey]int, len(stored))
		}
		out[key] = *e.Count
	}
	if err := checkStageFailures(out, failed); err != nil {
		return nil, err
	}
	return out, nil
}
