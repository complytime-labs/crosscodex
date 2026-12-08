//go:build !integration

package promptsafe_test

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	"pgregory.net/rapid"

	"github.com/complytime-labs/crosscodex/pkg/promptsafe"
)

// Suite bootstrap lives in promptsafe_suite_test.go.

var _ = Describe("Property Specifications", Ordered, func() {
	// drawText mixes arbitrary strings with the characters the package exists
	// to neutralize, so the properties hit them far more often than uniform
	// draws would.
	drawText := func(t *rapid.T) string {
		parts := rapid.SliceOf(rapid.OneOf(
			rapid.String(),
			rapid.SampledFrom([]string{
				"<", ">", "&", "&amp;", "\uff1c", "\ufe65", "\u202e", "\u200b", "\U000E0041",
				"\x00", "\x1b", "\r\n", "\t", " ", "\xff", "\ufb01", "\ufdfa", "é",
			}),
		)).Draw(t, "parts")
		return strings.Join(parts, "")
	}

	// plain reports whether s holds no control, format or separator
	// character other than the space.
	plain := func(s string) bool {
		for _, r := range s {
			if r != ' ' && (unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Z, r)) {
				return false
			}
		}
		return true
	}

	It("Clean returns valid UTF-8 without NUL within the byte bound", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			raw := drawText(t)
			n := rapid.IntRange(0, 64).Draw(t, "n")
			got := promptsafe.Clean(raw, n)
			if !utf8.ValidString(got) || strings.Contains(got, "\x00") || len(got) > n {
				t.Fatalf("Clean(%q, %d) = %q", raw, n, got)
			}
		})
	})

	It("Display returns trimmed, plain, valid text within the byte bound", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			raw := drawText(t)
			n := rapid.IntRange(0, 64).Draw(t, "n")
			got := promptsafe.Display(raw, n)
			if !utf8.ValidString(got) || len(got) > n || got != strings.TrimSpace(got) || !plain(got) {
				t.Fatalf("Display(%q, %d) = %q", raw, n, got)
			}
		})
	})

	It("Display is idempotent", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			raw := drawText(t)
			n := rapid.IntRange(0, 64).Draw(t, "n")
			once := promptsafe.Display(raw, n)
			if twice := promptsafe.Display(once, n); twice != once {
				t.Fatalf("Display(%q, %d) = %q, then %q", raw, n, once, twice)
			}
		})
	})

	It("Value never lets text close a tag and stays within the escaped byte bound", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			raw := drawText(t)
			n := rapid.IntRange(0, 64).Draw(t, "n")
			got := promptsafe.Value(raw, n)
			if !utf8.ValidString(got) || strings.ContainsAny(got, "<>") || len(got) > n || !plain(got) {
				t.Fatalf("Value(%q, %d) = %q", raw, n, got)
			}
		})
	})

	It("Text never lets text close a tag and stays within the escaped character bound", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			raw := drawText(t)
			n := rapid.IntRange(1, 64).Draw(t, "n")
			got := promptsafe.Text(raw, n)
			if !utf8.ValidString(got) || strings.ContainsAny(got, "<>") || utf8.RuneCountInString(got) > n || !plain(got) {
				t.Fatalf("Text(%q, %d) = %q", raw, n, got)
			}
		})
	})

	It("Text with a bound of 0 or less equals an unbounded Value", func() {
		rapid.Check(GinkgoT(), func(t *rapid.T) {
			raw := drawText(t)
			n := rapid.IntRange(-3, 0).Draw(t, "n")
			if got, want := promptsafe.Text(raw, n), promptsafe.Value(raw, math.MaxInt); got != want {
				t.Fatalf("Text(%q, %d) = %q, want %q", raw, n, got, want)
			}
		})
	})
})
