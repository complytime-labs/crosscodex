//go:build !integration

package callersafe_test

import (
	"errors"
	"fmt"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	"pgregory.net/rapid"

	"github.com/complytime-labs/crosscodex/pkg/callersafe"
)

// Suite bootstrap lives in callersafe_suite_test.go.

var _ = Describe("Property Specifications", Ordered, func() {
	drawText := func(t *rapid.T, label string) string {
		return rapid.OneOf(
			rapid.String(),
			rapid.StringN(0, callersafe.MaxMessageBytes+8, -1),
			rapid.SampledFrom([]string{"", " ", "Retry.", "a\nb", "\x1b[0m", "\u202e", "\xff", " "}),
		).Draw(t, label)
	}

	It("returns exactly the vouched message or nothing, never the cause", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			message := drawText(t, "message")
			cause := errors.New(drawText(t, "cause"))
			err := connect.NewError(connect.CodeUnavailable, fmt.Errorf("outer: %w", callersafe.Wrap(message, cause)))
			got, ok := callersafe.Message(err)
			if !ok {
				if got != "" {
					t.Fatalf("Message returned %q with ok false", got)
				}
				return
			}
			if got != message {
				t.Fatalf("Message = %q, want the vouched %q", got, message)
			}
			if got == "" || len(got) > callersafe.MaxMessageBytes || !utf8.ValidString(got) {
				t.Fatalf("Message accepted %q: empty, over the bound or not UTF-8", got)
			}
			for _, r := range got {
				if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
					t.Fatalf("Message accepted %q with %U", got, r)
				}
			}
		})
	})

	It("reports no message for any unmarked error, whatever its text", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			text := drawText(t, "text")
			for _, err := range []error{errors.New(text), connect.NewError(connect.CodeInternal, errors.New(text))} {
				if got, ok := callersafe.Message(err); ok || got != "" {
					t.Fatalf("Message(%v) = %q, %t; want no message", err, got, ok)
				}
			}
		})
	})
})
