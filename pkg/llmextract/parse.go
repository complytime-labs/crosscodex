package llmextract

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/complytime-labs/crosscodex/pkg/promptsafe"
)

const (
	// maxResponseBytes is the largest response ParseExtraction reads. A
	// response of up to maxControls short entries is far smaller; anything
	// bigger is a runaway generation.
	maxResponseBytes = 4 << 20
	// maxTitleBytes bounds a stored title.
	maxTitleBytes = 200
	// maxRefDigits bounds the digits of an element ref, so parsing it cannot
	// overflow; no chunk has 10^9 elements.
	maxRefDigits = 9
)

// idPattern is the form of an identifier ParseExtraction keeps.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._()-]{0,63}$`)

// ChunkItem is one accepted entry of a chunk's response: the elements
// chunk[Start:End] form one control.
type ChunkItem struct {
	// ID is the identifier printed in the first element, or "".
	ID string
	// Title is the cleaned model title (at most 200 bytes), or "".
	Title string
	// Start and End are the half-open range of chunk indexes the entry cites.
	Start, End int
}

// rawEntry is one response entry as decoded, before any check of its values.
type rawEntry struct {
	id, title string
	elements  []string
}

// ParseExtraction reads one chunk's model response, the security boundary
// between model output and stored data. chunk is the chunk the model saw;
// its elements are cited as e1..eN. maxControls is the most entries one
// response may hold.
//
// The response must be one JSON array (surrounding whitespace and at most one
// markdown code fence around the whole response are tolerated) of objects with
// exactly the keys id, title and elements, id and title optional. Anything
// else (prose, trailing data, unknown or duplicate keys, wrong types, more
// than maxControls entries, more than 4 MiB) returns an error wrapping
// ErrMalformedResponse and nothing else.
//
// A well-formed entry that cannot be trusted is dropped or repaired, counted
// in the returned map by the Reject* reason, and does not fail the response:
//   - elements empty, or a ref not of the form e<k> naming an element of the
//     chunk: dropped, RejectUnknownElement;
//   - refs not strictly ascending and consecutive: dropped,
//     RejectNonContiguous;
//   - refs an earlier kept entry already claimed: dropped, RejectOverlap;
//   - an id that does not match [A-Za-z0-9][A-Za-z0-9._()-]{0,63} or is not
//     printed verbatim in the entry's first element: kept with an empty id,
//     RejectInvalidID. An omitted or empty id is not a rejection.
//
// The title is the one model-written string that is stored. It is cleaned
// with promptsafe.Display and cut to 200 bytes; an empty title stays empty,
// none is made up. The returned items never carry model-written text apart
// from that title.
func ParseExtraction(response string, chunk []Element, maxControls int) ([]ChunkItem, map[string]int, error) {
	entries, err := decodeEntries(response, maxControls)
	if err != nil {
		return nil, nil, err
	}
	var items []ChunkItem
	rejected := map[string]int{}
	claimed := make([]bool, len(chunk))
	for _, e := range entries {
		first, last, reason := citedRange(e.elements, len(chunk))
		if reason == "" {
			for i := first; i <= last; i++ {
				if claimed[i] {
					reason = RejectOverlap
					break
				}
			}
		}
		if reason != "" {
			rejected[reason]++
			continue
		}
		for i := first; i <= last; i++ {
			claimed[i] = true
		}
		id := e.id
		if id != "" && (!idPattern.MatchString(id) || !strings.Contains(chunk[first].Content, id)) {
			rejected[RejectInvalidID]++
			id = ""
		}
		items = append(items, ChunkItem{ID: id, Title: promptsafe.Display(e.title, maxTitleBytes), Start: first, End: last + 1})
	}
	return items, rejected, nil
}

// citedRange returns the first and last chunk index an entry cites, or the
// rejection reason when its refs are empty, unknown or not consecutive.
func citedRange(refs []string, chunkLen int) (first, last int, reason string) {
	if len(refs) == 0 {
		return 0, 0, RejectUnknownElement
	}
	indexes := make([]int, len(refs))
	for i, r := range refs {
		n, ok := refIndex(r)
		if !ok || n >= chunkLen {
			return 0, 0, RejectUnknownElement
		}
		indexes[i] = n
	}
	for i := 1; i < len(indexes); i++ {
		if indexes[i] != indexes[i-1]+1 {
			return 0, 0, RejectNonContiguous
		}
	}
	return indexes[0], indexes[len(indexes)-1], ""
}

// refIndex returns the zero-based chunk index an "e<k>" ref names, k >= 1 with
// no sign, leading zero or other text.
func refIndex(ref string) (int, bool) {
	digits, ok := strings.CutPrefix(ref, "e")
	if !ok || digits == "" || len(digits) > maxRefDigits || digits[0] == '0' {
		return 0, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	if err != nil {
		return 0, false
	}
	return n - 1, true
}

// decodeEntries checks the shape of a response and returns its entries.
func decodeEntries(response string, maxControls int) ([]rawEntry, error) {
	if len(response) > maxResponseBytes {
		return nil, malformed("it is larger than %d bytes", maxResponseBytes)
	}
	dec := json.NewDecoder(strings.NewReader(stripFence(strings.TrimSpace(response))))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil, malformed("it is not a JSON array")
	}
	var entries []rawEntry
	for dec.More() {
		if len(entries) >= maxControls {
			return nil, malformed("it holds more than max_controls_per_chunk=%d entries", maxControls)
		}
		e, err := decodeEntry(dec)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
		return nil, malformed("the JSON array is not closed")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, malformed("it has data after the JSON array")
	}
	return entries, nil
}

// decodeEntry reads one object with the keys id, title and elements, each at
// most once and of the right type.
func decodeEntry(dec *json.Decoder) (rawEntry, error) {
	var e rawEntry
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return e, malformed("an entry is not a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		key, isString := tok.(string)
		if err != nil || !isString {
			return e, malformed("an entry has an unreadable key")
		}
		if seen[key] {
			return e, malformed("an entry repeats the key %q", key)
		}
		seen[key] = true
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return e, malformed("an entry's %q value is not valid JSON", key)
		}
		switch key {
		case "id":
			err = unmarshalString(raw, &e.id)
		case "title":
			err = unmarshalString(raw, &e.title)
		case "elements":
			err = unmarshalStrings(raw, &e.elements)
		default:
			return e, malformed("an entry has the unknown key %q", key)
		}
		if err != nil {
			return e, malformed("an entry's %q value has the wrong type", key)
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return e, malformed("an entry is not closed")
	}
	return e, nil
}

// unmarshalString decodes raw into dst, which must be a JSON string: null is
// refused, where json.Unmarshal would leave dst unset.
func unmarshalString(raw json.RawMessage, dst *string) error {
	if len(raw) == 0 || raw[0] != '"' {
		return errors.New("not a string")
	}
	return json.Unmarshal(raw, dst)
}

// unmarshalStrings decodes raw into dst, which must be a JSON array of
// strings: null is refused.
func unmarshalStrings(raw json.RawMessage, dst *[]string) error {
	if len(raw) == 0 || raw[0] != '[' {
		return errors.New("not an array")
	}
	return json.Unmarshal(raw, dst)
}

// stripFence removes one markdown code fence (```json or ```) that wraps all
// of s, which models add around JSON. Any other s is returned unchanged.
func stripFence(s string) string {
	if len(s) < 6 || !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") {
		return s
	}
	inner := strings.TrimPrefix(s[3:len(s)-3], "json")
	if strings.Contains(inner, "```") {
		return s
	}
	return strings.TrimSpace(inner)
}

// malformed returns an error wrapping ErrMalformedResponse that says why. It
// never quotes the response, which is model output.
func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformedResponse, fmt.Sprintf(format, args...))
}
