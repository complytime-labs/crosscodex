package llmextract

import "strings"

// Chunk splits elements into consecutive chunks for one LLM call each. It
// fills each chunk greedily, in order, with elements whose Content lengths
// (bytes) sum to at most chunkChars; an element longer than chunkChars is a
// chunk by itself, never split or dropped. Elements whose Content is empty or
// only whitespace carry nothing and are left out. The result is
// deterministic: concatenating the chunks yields exactly the non-blank input
// elements, in order.
func Chunk(elements []Element, chunkChars int) [][]Element {
	chunks := [][]Element{}
	var current []Element
	size := 0
	for _, e := range elements {
		if strings.TrimSpace(e.Content) == "" {
			continue
		}
		if len(current) > 0 && size+len(e.Content) > chunkChars {
			chunks = append(chunks, current)
			current, size = nil, 0
		}
		current = append(current, e)
		size += len(e.Content)
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}
