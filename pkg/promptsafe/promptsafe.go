package promptsafe

import (
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var (
	// breaks matches runs of control characters (newlines and tabs
	// included) and Unicode separators (spaces, line and paragraph
	// separators).
	breaks = regexp.MustCompile(`[\p{Cc}\p{Z}]+`)
	// invisibles matches Unicode format characters (zero-width
	// characters, bidi overrides, tag characters). They render as nothing, so
	// removing them, rather than turning them into a space, leaves the text a
	// human reviewer sees; tag characters can otherwise smuggle hidden text
	// to the model.
	invisibles = regexp.MustCompile(`\p{Cf}+`)
	// escaper entity-encodes the characters that could open or close a
	// prompt tag.
	escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
)

// Clean makes s storable in PostgreSQL text and jsonb, which reject NUL
// and invalid UTF-8, and cuts it to at most n bytes on a rune boundary.
func Clean(s string, n int) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "�")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Display makes untrusted text safe to show as one line, in a prompt
// or a terminal: it repairs invalid UTF-8, removes Unicode format
// characters, collapses control and separator runs to one space, caps the
// result at maxBytes on a rune boundary and trims it. maxBytes must be >= 0;
// callers pass constants, so it is not clamped.
func Display(s string, maxBytes int) string {
	// Repair invalid UTF-8 first: stripping an invisible rune from between the
	// bytes of a split sequence would otherwise splice them into a new rune such as U+202E.
	s = strings.ToValidUTF8(s, "�")
	s = breaks.ReplaceAllString(invisibles.ReplaceAllString(s, ""), " ")
	return strings.TrimSpace(Clean(s, maxBytes))
}

// Value makes an untrusted short value safe to render inside a prompt
// tag: normalized (Display plus NFKC), cut so the entity-escaped result is at most maxBytes
// bytes, trimmed, then escaped so no character can close the tag. The cut
// falls between source characters, so it never splits an entity or a rune.
func Value(s string, maxBytes int) string {
	return escapeWithin(normalized(s), maxBytes, utf8.RuneLen)
}

// Text is Value for long untrusted text, such as a control
// statement, whose bound is configured in characters (the pair analyzers'
// max_source_chars / max_target_chars): the entity-escaped result is at most
// maxChars runes (0 or less disables the bound). Cleaning comes first, so
// invisible characters do not use up the bound.
func Text(s string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = math.MaxInt
	}
	return escapeWithin(normalized(s), maxChars, func(rune) int { return 1 })
}

// normalized is Display, uncapped, with NFKC normalization between
// the UTF-8 repair and the format-character removal: compatibility
// look-alikes such as fullwidth U+FF1C/U+FF1E and small-form U+FE64/U+FE65
// fold to ASCII < and >, which escapeWithin then escapes. NFKC can lengthen
// a string, so callers cap after it. Display itself does not normalize:
// it shows stored values to an operator, who should see them as stored.
func normalized(s string) string {
	return Display(norm.NFKC.String(strings.ToValidUTF8(s, "�")), math.MaxInt)
}

// escapeWithin cuts s at the longest prefix whose entity-escaped size is at
// most limit, where size sums width over the runes left unescaped and the
// entity length for &, < and >; it then trims and escapes the prefix.
func escapeWithin(s string, limit int, width func(rune) int) string {
	n := 0
	for i, r := range s {
		w := width(r)
		switch r {
		case '&':
			w = len("&amp;")
		case '<', '>':
			w = len("&lt;")
		}
		if n+w > limit {
			s = s[:i]
			break
		}
		n += w
	}
	return escaper.Replace(strings.TrimSpace(s))
}
