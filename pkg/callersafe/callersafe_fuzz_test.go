package callersafe_test

import (
	"errors"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/complytime-labs/crosscodex/pkg/callersafe"
)

// FuzzMessage checks that Message accepts only one printable line within
// MaxMessageBytes and returns it unchanged, never the cause.
func FuzzMessage(f *testing.F) {
	for _, seed := range [][2]string{
		{"The model server did not answer in time. Nothing was stored. Retry the import.", "dial tcp 10.0.3.7:5432"}, // valid
		{"", "cause"}, // invalid: empty
		{strings.Repeat("é", callersafe.MaxMessageBytes/2), ""},               // boundary: exactly the bound, multi-byte
		{strings.Repeat("a", callersafe.MaxMessageBytes+1), ""},               // boundary: one byte over
		{"Retry.\nERROR: forged line", "secret"},                              // attack: a forged log or terminal line
		{"Retry.\x1b]8;;https://evil.example\x07click\x1b]8;;\x07", "secret"}, // attack: terminal hyperlink escape
		{"Retry.\u202egnp.exe", "secret"},                                     // attack: bidi override
		{"Retry.\xff\xfe", "secret"},                                          // invalid UTF-8
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, message, cause string) {
		got, ok := callersafe.Message(callersafe.Wrap(message, errors.New(cause)))
		if !ok {
			if got != "" {
				t.Fatalf("Message returned %q with ok false", got)
			}
			return
		}
		if got != message {
			t.Fatalf("Message = %q, want %q", got, message)
		}
		if strings.TrimSpace(got) == "" || len(got) > callersafe.MaxMessageBytes || !utf8.ValidString(got) {
			t.Fatalf("Message accepted %q: blank, over the bound or not UTF-8", got)
		}
		for _, r := range got {
			if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
				t.Fatalf("Message accepted %q with %U", got, r)
			}
		}
	})
}
