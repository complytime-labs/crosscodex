// Package llmextract finds the controls in a document that has no
// recognisable structure, by asking an LLM which layout elements form which
// control.
//
// The ingestion service converts a PDF, DOCX, HTML or text document and, when
// it finds no headings, tables or numbered lines, returns it as an ordered
// list of layout elements with no roles. Extract takes that list, splits it
// into chunks (Chunk), asks the model once per chunk, and returns one Item
// per control it found.
//
// # Security model
//
// The model never writes stored text. It returns references to the elements
// it was shown; an Item's Text is the referenced source elements, joined.
// Document content is untrusted input to the prompt, so:
//   - every element is cleaned and entity-escaped with promptsafe.Text
//     (which turns <, > and & into entities, so content cannot close the
//     <element> or <document> tag) and is labelled with a chunk-local id
//     (e1, e2, ...), never its source Ref, which is untrusted too;
//   - ParseExtraction is the boundary that accepts a response: it accepts one
//     JSON array of exactly-shaped entries, drops an entry that cites an
//     unknown, non-contiguous or already-claimed element, and drops an id
//     that is not printed in the entry's first element;
//   - the title is the only model-written string that is stored, so it is
//     cleaned with promptsafe.Display and bounded to 200 bytes;
//   - extraction is all-or-nothing: a chunk whose response is malformed twice,
//     or any transport error, fails the whole call with no partial Result. A
//     call that timed out is re-sent, keeping the other chunks' answers, only
//     up to Options.TimeoutRetries times per chunk (0 by default in config,
//     because the timed-out call may already have been billed).
//
// # Wiring contract
//
// The catalog import path calls Extract, best effort, on a converted
// document that came back without structure. The caller owns:
//   - building the Extractor with New, from the LLM client and prompt
//     registry it shares with the analyzers, and WithTelemetry;
//   - resolving the tenant's settings with config.LLMExtractionConfig.ForTenant
//     (key catalog.llm_extraction), skipping extraction when Enabled is false,
//     and copying that LLMExtractionTenantConfig into Options field by field;
//   - putting the tenant in ctx (tenant.WithTenant): Extract refuses a ctx
//     without one and makes no LLM call;
//   - pre-checking the cost: Extract returns a *TooManyChunksError, which
//     matches ErrTooManyChunks, before any LLM call when the document needs
//     more than Options.MaxChunks calls; the caller adds the document's
//     identity and advice to it;
//   - recording provenance: RecipeHash, with the input's content hash, the
//     Extractor.Prompt identity and the model revision, identifies the
//     inputs, prompt and settings that produced a result; Report.Observed
//     lists the model and deployment the gateway reported.
//
// The prompt is "structured-extract" in pkg/prompt/defaults; a tenant or
// project layer may override it, and Extractor.Prompt reports the version and
// template hash actually used.
package llmextract
