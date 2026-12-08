package analyzer

import (
	"math"
	"regexp"
	"strings"

	"github.com/complytime-labs/crosscodex/pkg/promptsafe"
)

// MaxPromptValueBytes caps a short untrusted value (a name, ID, type,
// level or ancestor title) rendered into a prompt with PromptValue, before
// escaping.
const MaxPromptValueBytes = 200

var (
	// exportStripped matches what CleanExport removes: C0 controls except
	// tab and newline, DEL, C1 controls, bidi embeddings and overrides,
	// bidi isolates and tag characters. Other Cf characters (ZWJ, ZWNJ,
	// LRM, RLM, ALM, soft hyphen) are kept because scripts need them.
	exportStripped = regexp.MustCompile(`[\x00-\x08\x0B-\x1F\x7F\x{80}-\x{9F}\x{202A}-\x{202E}\x{2066}-\x{2069}\x{E0000}-\x{E007F}]+`)
)

// MaxStoredJustificationBytes bounds a model's justification or reason kept
// in a stored analyzer result, applied with CleanText. The artifacts
// adjudication panel does not use it: it keeps its own bound
// (maxJustificationChars in internal/analyzer/artifacts).
const MaxStoredJustificationBytes = 2000

// CleanText makes s storable in PostgreSQL text and jsonb and cuts it to at
// most n bytes on a rune boundary. It is promptsafe.Clean.
func CleanText(s string, n int) string {
	return promptsafe.Clean(s, n)
}

// CleanDisplay makes untrusted text safe to show as one line, in a prompt
// or a terminal. It is promptsafe.Display.
func CleanDisplay(s string, maxBytes int) string {
	return promptsafe.Display(s, maxBytes)
}

// CleanExport makes untrusted text safe for a CSV, XLSX or Markdown cell
// without changing what a reader sees: it repairs invalid UTF-8, turns CRLF
// and lone CR into LF, removes exportStripped characters (terminal escapes, bidi
// overrides, tag characters), keeps tabs, newlines and script joiners, caps
// the result at maxBytes on a rune boundary and trims it. maxBytes must be
// >= 0.
func CleanExport(s string, maxBytes int) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = exportStripped.ReplaceAllString(s, "")
	return strings.TrimSpace(CleanText(s, maxBytes))
}

// PromptValue makes an untrusted short value safe to render inside a prompt
// tag, at most maxBytes bytes after escaping. It is promptsafe.Value.
func PromptValue(s string, maxBytes int) string {
	return promptsafe.Value(s, maxBytes)
}

// PromptText makes long untrusted text safe to render inside a prompt tag,
// at most maxChars characters after escaping (0 or less disables the bound).
// It is promptsafe.Text.
func PromptText(s string, maxChars int) string {
	return promptsafe.Text(s, maxChars)
}

// MaxPromptContextBytes bounds the hierarchy breadcrumb a prompt carries for
// one control.
const MaxPromptContextBytes = 600

const (
	contextSeparator = " > "
	contextElision   = "… > "
)

// PromptContext makes an untrusted hierarchy breadcrumb (segments joined by
// " > ") safe to render in a prompt and at most maxBytes bytes long. Each
// segment is hardened with PromptValue, so the separators stay literal. When
// the result is too long, leading segments are dropped and the nearest ones
// kept behind a "… > " prefix. If even the last segment plus the prefix does
// not fit, the last segment is returned alone, cut with PromptValue when it
// still exceeds the bound. The cut never splits a rune.
func PromptContext(context string, maxBytes int) string {
	raw := strings.Split(context, contextSeparator)
	segments := make([]string, len(raw))
	for i, seg := range raw {
		segments[i] = PromptValue(seg, math.MaxInt)
	}
	if joined := strings.Join(segments, contextSeparator); len(joined) <= maxBytes {
		return joined
	}
	for i := 1; i < len(segments); i++ {
		if cut := contextElision + strings.Join(segments[i:], contextSeparator); len(cut) <= maxBytes {
			return cut
		}
	}
	return PromptValue(raw[len(raw)-1], maxBytes)
}
