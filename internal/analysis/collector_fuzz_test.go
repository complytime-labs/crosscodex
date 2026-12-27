package analysis_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/complytime-labs/crosscodex/internal/analysis"
)

// FuzzClassifyResult checks the allowlist over a worker's X-Error header,
// which arrives untrusted from the bus: every code yields a member of the
// closed reason set, a known code names itself, nothing else ever does, and
// the code's text never reaches the error.
func FuzzClassifyResult(f *testing.F) {
	f.Add("timeout")
	f.Add("output_truncated")
	f.Add("llm_error")
	f.Add("tenant_config_error")
	f.Add("")
	f.Add("redispatch_failed")
	f.Add("timeout\x00")
	f.Add("tenant-b\x1b[2J\n")
	f.Add(strings.Repeat("rate_limited", 500))

	f.Fuzz(func(t *testing.T, code string) {
		reason, err := analysis.ExportClassifyResult(code)
		if err == nil {
			t.Fatalf("code %q: no error", code)
		}
		if !slices.Contains(analysis.ExportFailureReasons(), reason) {
			t.Fatalf("code %q: reason %q is not in the closed set", code, reason)
		}
		if reason != analysis.FailureOther && string(reason) != code {
			t.Fatalf("code %q: reason %q names another code", code, reason)
		}
		if reason == analysis.FailureInvalidResult || reason == analysis.FailureRedispatchFailed {
			t.Fatalf("code %q: reason %q is the collector's own, never a worker's", code, reason)
		}
		if (reason == analysis.FailureOther || reason == analysis.FailureLLMError) && err.Error() != analysis.ErrTaskFailed.Error() {
			t.Fatalf("code %q: error %q, want the fixed %q, which echoes nothing", code, err, analysis.ErrTaskFailed)
		}
	})
}
