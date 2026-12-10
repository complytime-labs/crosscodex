package llmextract

import (
	"errors"
	"fmt"
	"time"
)

// Rejection reasons counted in Report.Rejected. Each counts one model entry
// that was dropped or repaired; none fails the extraction.
const (
	// RejectUnknownElement: the entry cited no element, or one that is not
	// in its chunk. The entry is dropped.
	RejectUnknownElement = "unknown_element"
	// RejectNonContiguous: the cited elements are not consecutive and
	// ascending. The entry is dropped.
	RejectNonContiguous = "non_contiguous"
	// RejectOverlap: the entry cites an element an earlier kept entry of the
	// same response already claimed. The entry is dropped.
	RejectOverlap = "overlap"
	// RejectInvalidID: the entry's id is malformed or not printed in the
	// entry's first element. The entry is kept with an empty id.
	RejectInvalidID = "invalid_id"
	// RejectDuplicateID: the entry's id repeats an earlier item's id in the
	// document. The entry is kept with a generated id.
	RejectDuplicateID = "duplicate_id"
	// RejectReservedID: the entry's id has the form of a generated id
	// (llm-<n>). The entry is kept with a generated id.
	RejectReservedID = "reserved_id"
)

var (
	// ErrInvalidOptions is returned when Options, or an argument to New, is
	// unusable. The message names the field and the catalog.llm_extraction
	// setting that feeds it.
	ErrInvalidOptions = errors.New("invalid LLM extraction options")
	// ErrNoContent is returned when no element has any text, so there is
	// nothing to extract from.
	ErrNoContent = errors.New("no document text to extract from")
	// ErrTooManyChunks is returned, before any LLM call, when the document
	// needs more chunks than Options.MaxChunks. The error is a
	// *TooManyChunksError.
	ErrTooManyChunks = errors.New("document needs too many LLM extraction calls")
	// ErrMalformedResponse is returned for a model response that is not an
	// accepted JSON array (see ParseExtraction), and by Extract when a chunk
	// is malformed twice.
	ErrMalformedResponse = errors.New("malformed LLM extraction response")
	// ErrTimeout is returned by Extract, wrapped with
	// context.DeadlineExceeded, when Options.Timeout elapses before the
	// extraction finishes; a deadline from anywhere else does not match it.
	ErrTimeout = errors.New("LLM extraction timed out")
	// ErrInvalidItem is returned by CheckItem for an item Extract could not
	// have returned.
	ErrInvalidItem = errors.New("not an item LLM extraction returns")
)

// TooManyChunksError is the error Extract returns when the document needs
// more LLM calls than allowed. It matches ErrTooManyChunks with errors.Is;
// a caller extracts it with errors.As to read what the document needs.
type TooManyChunksError struct {
	// Needed is the number of LLM calls (chunks) the document needs.
	Needed int
	// ChunkChars and MaxChunks are the Options the count was made under.
	ChunkChars, MaxChunks int
}

// Error states the count and the limits; the caller adds the document's
// identity and advice.
func (e *TooManyChunksError) Error() string {
	return fmt.Sprintf("the document needs %d LLM extraction calls (one per chunk of chunk_chars=%d), over max_chunks=%d",
		e.Needed, e.ChunkChars, e.MaxChunks)
}

// Unwrap makes the error match ErrTooManyChunks.
func (e *TooManyChunksError) Unwrap() error { return ErrTooManyChunks }

// Element is one layout element of the source document.
type Element struct {
	// Ref is the source's element id: opaque, unique in the document, and
	// untrusted. It never reaches the prompt.
	Ref string
	// Content is the element's text, untrusted.
	Content string
}

// Options are the settings of one extraction. They mirror
// config.LLMExtractionTenantConfig (catalog.llm_extraction); every field
// must be set, none has a default here.
type Options struct {
	// Model is the LLM model alias the gateway resolves.
	Model string
	// ChunkChars is the most bytes of element content one chunk holds
	// (catalog.llm_extraction.chunk_chars); one longer element is a chunk
	// of its own.
	ChunkChars int
	// MaxChunks is the most chunks, so LLM calls, one document may need.
	MaxChunks int
	// MaxControlsPerChunk is the most entries one response may hold.
	MaxControlsPerChunk int
	// MaxTokens is the most tokens one response may use.
	MaxTokens int
	// Temperature is the sampling temperature, 0 to 2.
	Temperature float64
	// Concurrency is how many chunks are in flight at once.
	Concurrency int
	// Timeout bounds the whole extraction.
	Timeout time.Duration
	// TimeoutRetries is how many times one chunk's call is sent again after
	// it failed with llmclient.ErrTimeout while the extraction was within
	// Timeout (catalog.llm_extraction.timeout_retries); 0 or more. A re-send
	// is not a malformed-answer retry, and each is counted in Report.Calls
	// and Report.TimeoutRetries. It is not part of the recipe.
	TimeoutRetries int
	// AuditID is the job ID every LLM call of this extraction is audited
	// under. An import has no analysis job, so the caller supplies one that
	// ties the calls to the import (the catalog service uses "import-" and
	// the recipe hash). It is a NATS subject token: not empty, at most 128
	// bytes, only letters, digits, "-" and "_". It is not part of the recipe.
	AuditID string
}

// Item is one control the model found.
type Item struct {
	// ID is the identifier printed in the control's first element, or
	// "llm-<n>" (n is the item's 1-based position in the document) when the
	// model gave none, gave one the source does not print, or repeated one.
	// Unique within one Result.
	ID string
	// Title is the model's short title, cleaned and at most 200 bytes, or "".
	Title string
	// Text is the original Content of the referenced elements, joined with
	// "\n". It is never model output.
	Text string
	// Refs are the Refs of the source elements, contiguous, in document order.
	Refs []string
}

// Call is the model identity one gateway response reported.
type Call struct {
	// Model is the model name in the response.
	Model string
	// Deployment is the gateway's deployment identifier
	// (llmclient.DeploymentHeader), "" when the gateway sends none.
	Deployment string
}

// Report counts what one extraction did, for the operator and the auditor.
type Report struct {
	// Chunks is the number of chunks, and so the minimum number of calls.
	Chunks int
	// Calls is the number of LLM calls made, retries included.
	Calls int
	// TimeoutRetries is the number of calls, of Calls, re-sent because the
	// previous call for the same chunk timed out.
	TimeoutRetries int
	// Controls is len(Result.Items).
	Controls int
	// UnassignedElements is the number of non-blank elements no item cites.
	UnassignedElements int
	// ChunksWithoutControls is the number of chunks from which no item was
	// kept: the model returned [], or every entry was rejected.
	ChunksWithoutControls int
	// Rejected counts entries dropped or repaired, by Reject* reason.
	Rejected map[string]int
	// Observed lists the distinct model identities the gateway reported,
	// sorted by Model then Deployment.
	Observed []Call
}

// Result is a successful extraction: the items in document order, and the
// report.
type Result struct {
	Items  []Item
	Report Report
}

// Prompt identifies the prompt templates an Extractor renders.
type Prompt struct {
	// Name and Version are the resolved template's name and version.
	Name, Version string
	// TemplateSHA256 is the hex SHA-256 of the resolved templates (system,
	// user and few-shot examples) before variable substitution, so a
	// tenant or project override of the prompt changes it.
	TemplateSHA256 string
}
