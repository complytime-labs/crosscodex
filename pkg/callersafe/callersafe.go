package callersafe

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxMessageBytes bounds a message Message returns. A longer one is not
// returned at all, rather than cut, so the caller never gets half a sentence.
const MaxMessageBytes = 1024

// Error is an error whose message its author vouches is safe to show the
// caller, wrapping a cause that is not. Build it with Wrap.
type Error struct {
	message string
	cause   error
}

// Wrap returns an error that carries message, which the code calling Wrap
// vouches is safe to return to the caller, and cause, which it does not.
//
// message must be built only from the backend's own words, values the
// caller already knows (what it sent, IDs it was given) and configuration
// key names: never from cause, from another service's text, from a model's
// answer, or from a configuration value, a host, a path or a storage key the
// caller was not given. It should be one line saying what happened and what
// to do. cause is for the server log only.
func Wrap(message string, cause error) error {
	return &Error{message: message, cause: cause}
}

// Error returns the message and the cause, for the server log. It is not the
// text to return to the caller: that is Message.
func (e *Error) Error() string {
	if e.cause == nil {
		return e.message
	}
	return e.message + ": " + e.cause.Error()
}

// Unwrap returns the cause, so errors.Is and errors.As see through the
// marker.
func (e *Error) Unwrap() error { return e.cause }

// Message returns the vouched message of the first *Error in err's chain,
// and true, when there is one and it is a single printable line of at most
// MaxMessageBytes. Otherwise, including for every error without the marker,
// it returns "" and false, and the caller must treat err as unvouched.
func Message(err error) (string, bool) {
	var marked *Error
	if !errors.As(err, &marked) || !printableLine(marked.message) {
		return "", false
	}
	return marked.message, true
}

// printableLine reports whether s is non-blank valid UTF-8 within
// MaxMessageBytes, with no control, format (such as a bidi override) or line
// or paragraph separator character, so it cannot forge a second log or
// terminal line or reorder what a terminal shows.
func printableLine(s string) bool {
	if strings.TrimSpace(s) == "" || len(s) > MaxMessageBytes || !utf8.ValidString(s) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
	}) < 0
}
