package llmextract

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"strconv"
)

// recipeDomain separates RecipeHash from every other SHA-256 in the system
// and versions its layout.
const recipeDomain = "crosscodex.llm-extraction.v1\n"

// RecipeHash identifies everything that decides an extraction's result apart
// from the model's own variation: the input document (inputHash, its content
// hash), the prompt (p, from Extractor.Prompt), the model and its revision
// (modelRevision, as the gateway reports it; "" when unknown), and the
// Options that change the output: Model, Temperature, MaxTokens, ChunkChars
// and MaxControlsPerChunk. Concurrency, Timeout, TimeoutRetries and MaxChunks
// do not change the result and are left out. Equal recipes call for equal results; a
// different hash means a different recipe, so an auditor can tell a re-run
// that should match from one that need not.
//
// Each field is length-prefixed, so values cannot run into each other.
func RecipeHash(inputHash string, p Prompt, modelRevision string, o Options) string {
	h := sha256.New()
	h.Write([]byte(recipeDomain))
	for _, field := range []string{
		inputHash, p.Name, p.Version, p.TemplateSHA256, o.Model, modelRevision,
		strconv.FormatFloat(o.Temperature, 'g', -1, 64),
		strconv.Itoa(o.MaxTokens), strconv.Itoa(o.ChunkChars), strconv.Itoa(o.MaxControlsPerChunk),
	} {
		writeField(h, field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// writeField writes s to h behind its 8-byte big-endian length.
func writeField(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	h.Write([]byte(s))
}
