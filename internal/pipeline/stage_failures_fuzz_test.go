package pipeline_test

import (
	"errors"
	"testing"

	"github.com/complytime-labs/crosscodex/internal/pipeline"
)

// FuzzDecodeStageFailures checks the read of job_stage_progress.failures,
// which anyone able to write the table can set: it never panics, refuses
// with ErrInvalidStageFailures, and what it accepts keeps the contract and
// round-trips through the store's encoding.
func FuzzDecodeStageFailures(f *testing.F) {
	f.Add([]byte(`[]`), 0)
	f.Add([]byte(`[{"reason":"timeout","model":"panel-2","count":2}]`), 2)
	f.Add([]byte(`[{"reason":"timeout","model":"panel-2","count":2}]`), 3)
	f.Add([]byte(`{"timeout":{"panel-2":1}}`), 1)
	f.Add([]byte(`[{"reason":"other","model":"\u0000","count":1}]`), 1)
	f.Add([]byte(`[{"reason":"timeout","model":"p","count":1},{"reason":"timeout","model":"p","count":1}]`), 2)
	f.Add([]byte(`[{"reason":"timeout","model":"","count":9223372036854775807},{"reason":"other","model":"","count":1}]`), 0)
	f.Add([]byte(`null`), 0)

	f.Fuzz(func(t *testing.T, raw []byte, failed int) {
		got, err := pipeline.ExportDecodeStageFailures(raw, failed)
		if err != nil {
			if !errors.Is(err, pipeline.ErrInvalidStageFailures) {
				t.Fatalf("decode %q: error %v does not wrap ErrInvalidStageFailures", raw, err)
			}
			return
		}
		sum := 0
		for _, n := range got {
			sum += n
		}
		if sum != failed {
			t.Fatalf("decode %q: accepted counts summing to %d, tasks_failed %d", raw, sum, failed)
		}
		encoded, err := pipeline.ExportEncodeStageFailures(got, failed)
		if err != nil {
			t.Fatalf("decode %q: accepted a breakdown the store refuses to write: %v", raw, err)
		}
		again, err := pipeline.ExportDecodeStageFailures([]byte(encoded), failed)
		if err != nil || len(again) != len(got) {
			t.Fatalf("decode %q: encoding %s does not read back: %v", raw, encoded, err)
		}
	})
}
