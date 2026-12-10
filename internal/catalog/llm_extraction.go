package catalog

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	crosscodexv1 "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/pkg/callersafe"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/complytime-labs/crosscodex/pkg/storage"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
)

// This file imports unstructured ingestion output (schema 1.8,
// structure_method none) by asking an LLM which layout elements form which
// control (pkg/llmextract). The model only chooses elements: every stored
// control's text is the source elements, joined.

// LLMExtractorName is the provenance extractor name of a catalog whose
// controls an LLM extracted from unstructured ingestion output. Its extractor
// version is the version of the prompt that extracted them.
const LLMExtractorName = "crosscodex-llm-extract"

const (
	// structureTierLLM labels an import of unstructured output in
	// crosscodex.catalog.structured.total and the structure.tier span
	// attribute.
	structureTierLLM = "llm_extract"

	// llmExtractionKeyPrefix is where an extraction is stored, under
	// <prefix><recipe hash>.json. The key is tenant-relative: the
	// storage.Provider the service is given resolves it in the calling
	// tenant's own store (the daemon's storage.NewTenantRouter opens one
	// directory or key prefix per tenant from the tenant on ctx; the embedded
	// daemon serves one tenant), so one tenant's extraction is never found
	// by another.
	llmExtractionKeyPrefix = "llm-extractions/"

	// Results of crosscodex.catalog.llm_extraction.evicted.total.
	evictionEvicted = "evicted"
	evictionError   = "error"

	// extractionRecordFormat versions the stored record's layout.
	extractionRecordFormat = "crosscodex.llm-extraction-record.v1"

	// llmCatalogHashPrefix separates an LLM-extracted catalog's content hash
	// from every other SHA-256 and versions its layout.
	llmCatalogHashPrefix = "crosscodex.llm-extracted.v1\n"
)

// extractionKeyPattern matches the key of an extraction record, and nothing
// else under llmExtractionKeyPrefix: only such keys are counted or deleted.
var extractionKeyPattern = regexp.MustCompile(`^` + llmExtractionKeyPrefix + `[0-9a-f]{64}\.json$`)

// errNoCatalogName refuses an import that would store a nameless catalog: a
// blank name shows as a blank in prompts and run status.
var errNoCatalogName = errors.New(
	"the document has no title and no catalog name was given, so the catalog would have no name. " +
		"Import it again with a name (crosscodex catalog import --name \"<name>\" <file>, API field catalog_name). Nothing was stored")

// ControlExtractor finds the controls in a document that has no recognisable
// structure. *llmextract.Extractor implements it; see that package for the
// contract of each method.
type ControlExtractor interface {
	Prompt(ctx context.Context) (llmextract.Prompt, error)
	Extract(ctx context.Context, elements []llmextract.Element, o llmextract.Options) (llmextract.Result, error)
}

// WithControlExtractor sets the extractor ParseCatalog asks for the controls
// of unstructured ingestion output. Without it such output is refused with
// FailedPrecondition. Wiring contract: cmd/crosscodexd passes
// llmextract.New(llmClient, promptRegistry, llmextract.WithTelemetry(...))
// to the catalog service of every role that imports documents, when
// catalog.llm_extraction is enabled for any tenant; the embedded CLI daemon
// has no LLM client and passes none.
func WithControlExtractor(e ControlExtractor) ServiceOption {
	return func(s *Service) { s.extractor = e }
}

// WithLLMExtraction sets the extraction settings, catalog.llm_extraction
// (resolved per tenant with ForTenant), and llm.model_revisions, whose entry
// for the extraction model is part of the recipe hash. Wiring contract:
// cmd/crosscodexd passes cfg.Catalog.LLMExtraction and cfg.LLM.ModelRevisions
// together with WithControlExtractor.
func WithLLMExtraction(cfg config.LLMExtractionConfig, modelRevisions map[string]string) ServiceOption {
	return func(s *Service) {
		s.llmExtraction = cfg
		s.modelRevisions = modelRevisions
	}
}

// extractionRecord is the stored result of one extraction, as canonical JSON
// (encoding/json of this struct: fixed field order, sorted map keys). It holds
// the document's requirement text, so it lives in the tenant's own store.
type extractionRecord struct {
	Format               string           `json:"format"`
	RecipeHash           string           `json:"recipe_hash"`
	IngestionContentHash string           `json:"ingestion_content_hash"`
	PromptName           string           `json:"prompt_name"`
	PromptVersion        string           `json:"prompt_version"`
	PromptTemplateSHA256 string           `json:"prompt_template_sha256"`
	Model                string           `json:"model"`
	ModelRevision        string           `json:"model_revision"`
	Temperature          float64          `json:"temperature"`
	MaxTokens            int              `json:"max_tokens"`
	ChunkChars           int              `json:"chunk_chars"`
	MaxControlsPerChunk  int              `json:"max_controls_per_chunk"`
	Observed             []extractionCall `json:"observed"`
	Items                []extractionItem `json:"items"`
	ItemsSHA256          string           `json:"items_sha256"`
	Report               extractionCounts `json:"report"`
}

// extractionItem is one extracted control: llmextract.Item.
type extractionItem struct {
	ID    string   `json:"id"`
	Title string   `json:"title"`
	Text  string   `json:"text"`
	Refs  []string `json:"refs"`
}

// extractionCall is one model identity the gateway reported: llmextract.Call.
type extractionCall struct {
	Model      string `json:"model"`
	Deployment string `json:"deployment"`
}

// extractionCounts is the extraction's llmextract.Report counts.
type extractionCounts struct {
	Chunks                int            `json:"chunks"`
	Calls                 int            `json:"calls"`
	Controls              int            `json:"controls"`
	UnassignedElements    int            `json:"unassigned_elements"`
	ChunksWithoutControls int            `json:"chunks_without_controls"`
	Rejected              map[string]int `json:"rejected"`
}

// itemsDigest is the hex SHA-256 of the canonical JSON of items.
func itemsDigest(items []extractionItem) (string, []byte, error) {
	encoded, err := json.Marshal(items)
	if err != nil {
		return "", nil, fmt.Errorf("encode extracted items: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), encoded, nil
}

// llmCatalogContentHash is an LLM-extracted catalog's content hash: SHA-256
// over llmCatalogHashPrefix, the recipe hash (64 hex characters) and the
// canonical JSON of the items. It covers the recipe, so two extractions of
// different recipes never share a catalog, and the items, so two different
// answers to the same recipe do not either; reusing an extraction reproduces
// the hash, and so the catalog ID.
func llmCatalogContentHash(recipe string, itemsJSON []byte) string {
	h := sha256.New()
	h.Write([]byte(llmCatalogHashPrefix))
	h.Write([]byte(recipe))
	h.Write(itemsJSON)
	return hex.EncodeToString(h.Sum(nil))
}

// maxObservedBytes bounds a stored model or deployment name, which reaches
// the API report and the signed attestation.
const maxObservedBytes = 256

// knownRejections are the llmextract.Reject* reasons a report may count.
var knownRejections = []string{llmextract.RejectUnknownElement, llmextract.RejectNonContiguous, llmextract.RejectOverlap,
	llmextract.RejectInvalidID, llmextract.RejectDuplicateID, llmextract.RejectReservedID}

// decodeExtractionRecord reads a stored extraction and checks that it may
// stand in for a new one, so that nothing a store could alter reaches a
// catalog, the API report or the attestation unchecked:
//   - it decodes strictly (known fields only, one JSON value);
//   - its format, recipe hash, ingestion content hash, prompt, model,
//     revision and settings equal want's (the recipe hash covers them, so a
//     difference is tampering);
//   - its items digest matches its items;
//   - every item is one Extract could return over elements: refs naming
//     consecutive elements of this document that no other item claims, text
//     equal to their content joined with "\n", a unique ID and a title that
//     pass llmextract.CheckItem;
//   - its counts are the ones its items and elements give: controls,
//     unassigned elements and chunks (llmextract.Chunk at its chunk size),
//     at least one call per chunk, at most every chunk without controls, and
//     only known rejection reasons;
//   - every observed model and deployment is printable and bounded.
//
// The error says which check failed and never quotes the record.
func decodeExtractionRecord(data []byte, want extractionRecord, elements []llmextract.Element) (extractionRecord, error) {
	var rec extractionRecord
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return extractionRecord{}, errors.New("it is not a stored extraction record")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return extractionRecord{}, errors.New("it has data after the record")
	}
	if rec.Format != extractionRecordFormat {
		return extractionRecord{}, errors.New("its format is not " + extractionRecordFormat)
	}
	if rec.RecipeHash != want.RecipeHash {
		return extractionRecord{}, errors.New("its recipe hash is not the key's")
	}
	if rec.IngestionContentHash != want.IngestionContentHash || rec.PromptName != want.PromptName ||
		rec.PromptVersion != want.PromptVersion || rec.PromptTemplateSHA256 != want.PromptTemplateSHA256 ||
		rec.Model != want.Model || rec.ModelRevision != want.ModelRevision || rec.Temperature != want.Temperature ||
		rec.MaxTokens != want.MaxTokens || rec.ChunkChars != want.ChunkChars || rec.MaxControlsPerChunk != want.MaxControlsPerChunk {
		return extractionRecord{}, errors.New("its document, prompt, model or settings are not the ones its recipe hash names")
	}
	digest, _, err := itemsDigest(rec.Items)
	if err != nil {
		return extractionRecord{}, err
	}
	if digest != rec.ItemsSHA256 {
		return extractionRecord{}, errors.New("its items do not match their digest")
	}
	if len(rec.Items) == 0 || rec.Report.Controls != len(rec.Items) {
		return extractionRecord{}, errors.New("its control count does not match its items")
	}
	index := make(map[string]int, len(elements))
	for i, e := range elements {
		index[e.Ref] = i
	}
	claimed := make([]bool, len(elements))
	assigned := 0
	ids := make(map[string]bool, len(rec.Items))
	for n, item := range rec.Items {
		if len(item.Refs) == 0 || ids[item.ID] {
			return extractionRecord{}, fmt.Errorf("item %d cites no element or repeats an ID", n)
		}
		ids[item.ID] = true
		texts := make([]string, len(item.Refs))
		for k, ref := range item.Refs {
			i, ok := index[ref]
			if !ok || claimed[i] || (k > 0 && i != index[item.Refs[k-1]]+1) {
				return extractionRecord{}, fmt.Errorf("item %d cites elements that are not consecutive, unclaimed elements of this document", n)
			}
			claimed[i] = true
			texts[k] = elements[i].Content
		}
		assigned += len(item.Refs)
		if item.Text != strings.Join(texts, "\n") {
			return extractionRecord{}, fmt.Errorf("item %d's text is not the text of the elements it cites", n)
		}
		first := elements[index[item.Refs[0]]].Content
		if err := llmextract.CheckItem(llmextract.Item{ID: item.ID, Title: item.Title}, n+1, first); err != nil {
			return extractionRecord{}, err
		}
	}
	chunks := len(llmextract.Chunk(elements, rec.ChunkChars))
	r := rec.Report
	switch {
	case r.UnassignedElements != len(elements)-assigned:
		return extractionRecord{}, errors.New("its unassigned count is not the one its items give")
	case r.Chunks != chunks || r.Calls < chunks || r.ChunksWithoutControls < 0 || r.ChunksWithoutControls > chunks:
		return extractionRecord{}, errors.New("its chunk or call counts are not ones this document gives")
	}
	for reason, count := range r.Rejected {
		if !slices.Contains(knownRejections, reason) || count < 0 {
			return extractionRecord{}, errors.New("it counts an unknown or negative rejection")
		}
	}
	for _, c := range rec.Observed {
		for _, v := range []string{c.Model, c.Deployment} {
			if len(v) > maxObservedBytes || strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
				return extractionRecord{}, errors.New("it names an observed model or deployment that is not printable or is too long")
			}
		}
	}
	return rec, nil
}

// extractControls imports unstructured output: it finds the controls with
// the extractor, or reuses a stored extraction of the same recipe, and
// returns them as a flat tree with prov set. Every refusal stores nothing and
// comes before any LLM call where it can: no extractor, extraction disabled
// for the tenant or refused by the request, no catalog name, or a document
// over max_chunks. count records the outcome under structureTierLLM.
func (s *Service) extractControls(ctx context.Context, prov *oscal.Provenance, tenantID string, req *crosscodexv1.ParseCatalogRequest, meta IngestionMeta, count func(tier, result string)) (*oscal.Tree, *crosscodexv1.LlmExtractionReport, *connect.Error) {
	documentID := req.GetDocumentId()
	refuse := func(result string, code connect.Code, format string, args ...any) (*oscal.Tree, *crosscodexv1.LlmExtractionReport, *connect.Error) {
		count(structureTierLLM, result)
		return nil, nil, connect.NewError(code, fmt.Errorf(format, args...))
	}
	tc := s.llmExtraction.ForTenant(tenantID)
	switch {
	case s.extractor == nil:
		return refuse("disabled", connect.CodeFailedPrecondition,
			"cannot import document %q: it has no recognisable structure (no headings, tables or numbered lines), and this server cannot extract controls with an LLM "+
				"(it has no LLM client, as in the embedded CLI daemon). Nothing was stored. Import it through a crosscodexd gateway with catalog.llm_extraction enabled, "+
				"or with a document mapping (--mapping <id>, API field ingestion_mapping)", documentID)
	case !tc.Enabled:
		return refuse("disabled", connect.CodeFailedPrecondition,
			"cannot import document %q: it has no recognisable structure (no headings, tables or numbered lines), and LLM extraction is disabled for this tenant "+
				"(catalog.llm_extraction.enabled is false). Nothing was stored. Ask an operator to enable catalog.llm_extraction for the tenant, "+
				"or import it with a document mapping (--mapping <id>, API field ingestion_mapping)", documentID)
	case req.GetLlmExtractionMode() == crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_REFUSE:
		return refuse("refused", connect.CodeFailedPrecondition,
			"cannot import document %q: it has no recognisable structure (no headings, tables or numbered lines), and the import asked not to use LLM extraction "+
				"(--no-llm-extraction, API field llm_extraction_mode REFUSE). Nothing was stored. Import it without --no-llm-extraction, "+
				"or with a document mapping (--mapping <id>, API field ingestion_mapping)", documentID)
	}
	// The name is checked here, before any LLM call, so no call is spent on an
	// import ParseCatalog would refuse.
	if strings.TrimSpace(req.GetCatalogName()) == "" && meta.CatalogTitle == "" {
		count(structureTierLLM, "unnamed")
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errNoCatalogName)
	}

	p, err := s.extractor.Prompt(ctx)
	if err != nil {
		count(structureTierLLM, "error")
		return nil, nil, s.internalError(ctx, "ParseCatalog", fmt.Errorf("resolve the LLM extraction prompt: %w", err))
	}
	opts := llmextract.Options{
		Model: tc.Model, ChunkChars: tc.ChunkChars, MaxChunks: tc.MaxChunks, MaxControlsPerChunk: tc.MaxControlsPerChunk,
		MaxTokens: tc.MaxTokens, Temperature: tc.Temperature, Concurrency: tc.Concurrency, Timeout: tc.Timeout,
		TimeoutRetries: tc.TimeoutRetries,
	}
	revision := s.modelRevisions[tc.Model]
	recipe := llmextract.RecipeHash(meta.ContentHash, p, revision, opts)
	key := llmExtractionKeyPrefix + recipe + ".json"
	// LLM calls are audited per job, and an import has none: the recipe hash
	// ties the audit records to this import's response and attestation.
	opts.AuditID = "import-" + recipe

	want := extractionRecord{
		RecipeHash: recipe, IngestionContentHash: meta.ContentHash, PromptName: p.Name, PromptVersion: p.Version,
		PromptTemplateSHA256: p.TemplateSHA256, Model: opts.Model, ModelRevision: revision, Temperature: opts.Temperature,
		MaxTokens: opts.MaxTokens, ChunkChars: opts.ChunkChars, MaxControlsPerChunk: opts.MaxControlsPerChunk,
	}
	rec, reused, err := s.storedExtraction(ctx, key, want, req.GetLlmExtractionMode(), meta.Elements)
	if err != nil {
		count(structureTierLLM, "error")
		return nil, nil, s.internalError(ctx, "ParseCatalog", err)
	}
	calls, timeoutRetries := 0, 0
	if !reused {
		var cerr *connect.Error
		rec, timeoutRetries, cerr = s.runExtraction(ctx, documentID, meta, p, opts, recipe, revision, count)
		if cerr != nil {
			return nil, nil, cerr
		}
		calls = rec.Report.Calls
		encoded, err := json.Marshal(rec)
		if err != nil {
			count(structureTierLLM, "error")
			return nil, nil, s.internalError(ctx, "ParseCatalog", fmt.Errorf("encode the LLM extraction of %q: %w", documentID, err))
		}
		// Stored before the catalog: should the catalog then fail to store,
		// the record is harmless, because the same recipe asks the same
		// question and a reuse reproduces the same catalog.
		if err := s.storage.Put(ctx, key, bytes.NewReader(encoded)); err != nil {
			count(structureTierLLM, "error")
			return nil, nil, s.internalError(ctx, "ParseCatalog", fmt.Errorf("store the LLM extraction of %q: %w", documentID, err))
		}
		s.evictExtractions(ctx, tenantID, key, tc.MaxStored)
	}

	items := make([]oscal.ControlItem, len(rec.Items))
	for i, it := range rec.Items {
		items[i] = oscal.ControlItem{ID: it.ID, Title: it.Title, Text: it.Text, Class: oscal.ClassRequirement}
	}
	tree, err := oscal.BuildTree(items)
	if err != nil {
		count(structureTierLLM, "error")
		return nil, nil, s.internalError(ctx, "ParseCatalog", fmt.Errorf("build the tree of the LLM extraction of %q: %w", documentID, err))
	}
	_, itemsJSON, err := itemsDigest(rec.Items)
	if err != nil {
		count(structureTierLLM, "error")
		return nil, nil, s.internalError(ctx, "ParseCatalog", err)
	}
	result := "structured"
	if reused {
		result = "reused"
	}
	count(structureTierLLM, result)
	prov.Format = FormatIngestion
	prov.SourceURI = documentID
	prov.ContentHash = llmCatalogContentHash(recipe, itemsJSON)
	prov.SetExtractor(LLMExtractorName, rec.PromptVersion)
	s.logger.InfoContext(ctx, "converted document imported by LLM extraction",
		"document_id", documentID, "recipe_hash", recipe, "reused", reused, "controls", len(rec.Items),
		"chunks", rec.Report.Chunks, "calls", calls, "timeout_retries", timeoutRetries, "unassigned_elements", rec.Report.UnassignedElements,
		"trace_id", telemetry.TraceIDFromContext(ctx))
	return tree, extractionReportProto(rec, reused, calls, timeoutRetries), nil
}

// evictExtractions keeps the tenant to at most limit extraction records after
// the record under keep was written: while there are more, it deletes the
// oldest, by LastModified then key. keep is never deleted, whatever its
// timestamp. Only keys matching extractionKeyPattern count or go. Eviction is
// best effort: a List or Delete failure is logged once, counted, and does not
// fail the import, whose record and catalog are stored. A pass that evicted
// something logs one INFO line, however many records went. The log holds the
// tenant, counts and the storage error, never document text.
func (s *Service) evictExtractions(ctx context.Context, tenantID, keep string, limit int) {
	count := func(result string, n int) {
		if s.extractionEvicted != nil && n > 0 {
			s.extractionEvicted.Add(ctx, int64(n), metric.WithAttributes(attribute.String("result", result)))
		}
	}
	listed, err := s.storage.List(ctx, llmExtractionKeyPrefix)
	if err != nil {
		count(evictionError, 1)
		s.logger.WarnContext(ctx, "could not list stored LLM extractions to enforce catalog.llm_extraction.max_stored; none were evicted",
			"tenant", tenantID, "max_stored", limit, "error", err)
		return
	}
	var records []storage.ObjectMetadata
	for _, m := range listed {
		if extractionKeyPattern.MatchString(m.Key) {
			records = append(records, m)
		}
	}
	excess := len(records) - limit
	if excess <= 0 {
		return
	}
	slices.SortFunc(records, func(a, b storage.ObjectMetadata) int {
		if c := cmp.Compare(a.LastModified, b.LastModified); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	evicted, failed := 0, 0
	var errs []error
	for _, m := range records {
		if evicted+failed == excess {
			break
		}
		if m.Key == keep {
			continue
		}
		if err := s.storage.Delete(ctx, m.Key); err != nil {
			failed++
			errs = append(errs, fmt.Errorf("delete %s: %w", m.Key, err))
			continue
		}
		evicted++
	}
	count(evictionEvicted, evicted)
	count(evictionError, failed)
	if evicted > 0 {
		// The only trace of why a re-import calls the LLM again: its stored
		// extraction was the oldest past the limit.
		s.logger.InfoContext(ctx, "evicted the oldest stored LLM extractions over catalog.llm_extraction.max_stored; re-importing their documents calls the LLM again",
			"tenant", tenantID, "evicted", evicted, "max_stored", limit)
	}
	if failed > 0 {
		s.logger.WarnContext(ctx, "could not evict every stored LLM extraction over catalog.llm_extraction.max_stored",
			"tenant", tenantID, "max_stored", limit, "stored", len(records), "evicted", evicted, "failed", failed, "error", errors.Join(errs...))
	}
}

// storedExtraction returns the stored extraction under key when mode allows
// reuse and the record passes decodeExtractionRecord. A missing or unusable
// record is not an error: it is a miss, and an unusable one is logged once,
// without its content. Only a storage failure other than not-found is an
// error.
func (s *Service) storedExtraction(ctx context.Context, key string, want extractionRecord, mode crosscodexv1.LlmExtractionMode, elements []llmextract.Element) (extractionRecord, bool, error) {
	if mode == crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_REEXTRACT {
		return extractionRecord{}, false, nil
	}
	reader, err := s.storage.Get(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		return extractionRecord{}, false, nil
	}
	if err != nil {
		return extractionRecord{}, false, fmt.Errorf("read the stored LLM extraction %s: %w", key, err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return extractionRecord{}, false, fmt.Errorf("read the stored LLM extraction %s: %w", key, err)
	}
	rec, err := decodeExtractionRecord(data, want, elements)
	if err != nil {
		s.logger.WarnContext(ctx, "stored LLM extraction not reused; extracting again", "key", key, "reason", err.Error())
		return extractionRecord{}, false, nil
	}
	return rec, true, nil
}

// runExtraction asks the extractor for the controls of meta's elements and
// returns them as a record, with the number of its calls re-sent after a
// timeout, mapping each failure to the error the caller can act on. The
// re-send count is not part of the record: it describes this import's calls,
// not the extraction a later import may reuse. Nothing is stored here.
func (s *Service) runExtraction(ctx context.Context, documentID string, meta IngestionMeta, p llmextract.Prompt, opts llmextract.Options, recipe, revision string, count func(tier, result string)) (extractionRecord, int, *connect.Error) {
	res, err := s.extractor.Extract(ctx, meta.Elements, opts)
	var tooMany *llmextract.TooManyChunksError
	switch {
	case errors.As(err, &tooMany):
		count(structureTierLLM, "too_many_chunks")
		return extractionRecord{}, 0, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"document %q needs %d LLM extraction calls (one per chunk of catalog.llm_extraction.chunk_chars=%d), over catalog.llm_extraction.max_chunks=%d. "+
				"Nothing was stored. Split the document and import the parts, import it with a document mapping (--mapping <id>), or ask an operator to raise max_chunks",
			documentID, tooMany.Needed, tooMany.ChunkChars, tooMany.MaxChunks))
	case errors.Is(err, llmextract.ErrNoContent) || err == nil && len(res.Items) == 0:
		count(structureTierLLM, "no_controls")
		return extractionRecord{}, 0, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"no controls could be extracted from document %q: the model found no requirements in its text. "+
				"Nothing was stored. Import it with a document mapping (--mapping <id>) if it does contain requirements", documentID))
	// The gateway withholds the text of Internal, DeadlineExceeded and
	// Unavailable errors, so the advice for these goes in a message vouched
	// for with callersafe.Wrap. It names no document: the storage key is
	// internal, and an import that failed never returned it. The cause can
	// quote the model's answer or name the LLM gateway's address, so it is
	// only wrapped, for the gateway to log once (CWE-209).
	case errors.Is(err, llmextract.ErrMalformedResponse):
		count(structureTierLLM, "malformed")
		return extractionRecord{}, 0, connect.NewError(connect.CodeInternal, callersafe.Wrap(
			"LLM extraction failed: the model twice answered part of the document with something other than the list of controls the extraction prompt asks for. "+
				"Nothing was stored. Retry the import, which may succeed; if it keeps failing, import the document with a document mapping (--mapping <id>), "+
				"or ask an operator to choose an extraction model that follows the format (catalog.llm_extraction.model).",
			fmt.Errorf("LLM extraction of %q: %w", documentID, err)))
	case errors.Is(err, llmextract.ErrTimeout):
		count(structureTierLLM, "timeout")
		return extractionRecord{}, 0, connect.NewError(connect.CodeDeadlineExceeded, callersafe.Wrap(
			"LLM extraction did not finish within catalog.llm_extraction.timeout, the limit on one import's whole extraction. Nothing was stored. "+
				"Retry the import later, when the model server is less busy; if it keeps failing, split the document and import the parts, "+
				"or ask an operator to raise catalog.llm_extraction.timeout or catalog.llm_extraction.concurrency.",
			fmt.Errorf("LLM extraction of %q, timeout %s: %w", documentID, opts.Timeout, err)))
	case errors.Is(err, llmclient.ErrTimeout):
		// One call outlasted llm.timeout while the extraction as a whole was
		// within its own. Transient, so the code clients retry on.
		count(structureTierLLM, "call_timeout")
		return extractionRecord{}, 0, connect.NewError(connect.CodeUnavailable, callersafe.Wrap(
			"LLM extraction failed: the model server did not answer one of the document's extraction calls within llm.timeout, which happens when it is busy with other work. "+
				"Nothing was stored. Retry the import later; if it keeps failing, ask an operator to raise llm.timeout or catalog.llm_extraction.timeout_retries, "+
				"or to lower catalog.llm_extraction.chunk_chars or catalog.llm_extraction.concurrency (calls beyond the model server's parallel slots wait in its queue).",
			fmt.Errorf("LLM extraction of %q: %w", documentID, err)))
	case err != nil && ctx.Err() != nil:
		count(structureTierLLM, "canceled")
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return extractionRecord{}, 0, connect.NewError(connect.CodeDeadlineExceeded, callersafe.Wrap(
				"LLM extraction stopped because the request's deadline passed before it finished. Nothing was stored. "+
					"Retry the import; if the client sets a request timeout, allow more time.",
				fmt.Errorf("LLM extraction of %q: %w", documentID, err)))
		}
		return extractionRecord{}, 0, connect.NewError(connect.CodeCanceled, fmt.Errorf(
			"LLM extraction of document %q stopped because the request ended. Nothing was stored", documentID))
	case err != nil:
		count(structureTierLLM, "error")
		return extractionRecord{}, 0, s.internalError(ctx, "ParseCatalog", fmt.Errorf("LLM extraction of %q: %w", documentID, err))
	}

	rec := extractionRecord{
		Format: extractionRecordFormat, RecipeHash: recipe, IngestionContentHash: meta.ContentHash,
		PromptName: p.Name, PromptVersion: p.Version, PromptTemplateSHA256: p.TemplateSHA256,
		Model: opts.Model, ModelRevision: revision, Temperature: opts.Temperature, MaxTokens: opts.MaxTokens,
		ChunkChars: opts.ChunkChars, MaxControlsPerChunk: opts.MaxControlsPerChunk,
		Observed: make([]extractionCall, len(res.Report.Observed)),
		Items:    make([]extractionItem, len(res.Items)),
		Report: extractionCounts{
			Chunks: res.Report.Chunks, Calls: res.Report.Calls, Controls: res.Report.Controls,
			UnassignedElements: res.Report.UnassignedElements, ChunksWithoutControls: res.Report.ChunksWithoutControls,
			Rejected: res.Report.Rejected,
		},
	}
	for i, c := range res.Report.Observed {
		rec.Observed[i] = extractionCall{Model: c.Model, Deployment: c.Deployment}
	}
	for i, it := range res.Items {
		rec.Items[i] = extractionItem{ID: it.ID, Title: it.Title, Text: it.Text, Refs: it.Refs}
	}
	digest, _, err := itemsDigest(rec.Items)
	if err != nil {
		count(structureTierLLM, "error")
		return extractionRecord{}, 0, s.internalError(ctx, "ParseCatalog", err)
	}
	rec.ItemsSHA256 = digest
	return rec, res.Report.TimeoutRetries, nil
}

// extractionReportProto is the API report of rec. calls is this import's
// LLM calls and timeoutRetries those of them re-sent after a timeout: both 0
// when reused.
func extractionReportProto(rec extractionRecord, reused bool, calls, timeoutRetries int) *crosscodexv1.LlmExtractionReport {
	out := &crosscodexv1.LlmExtractionReport{
		Model: rec.Model, PromptName: rec.PromptName, PromptVersion: rec.PromptVersion, RecipeHash: rec.RecipeHash,
		Chunks: int32(min(rec.Report.Chunks, math.MaxInt32)), Calls: int32(min(calls, math.MaxInt32)),
		Controls:              int32(min(rec.Report.Controls, math.MaxInt32)),
		UnassignedElements:    int32(min(rec.Report.UnassignedElements, math.MaxInt32)),
		ChunksWithoutControls: int32(min(rec.Report.ChunksWithoutControls, math.MaxInt32)),
		Reused:                reused, PromptTemplateSha256: rec.PromptTemplateSHA256, ModelRevision: rec.ModelRevision,
		IngestionContentHash: rec.IngestionContentHash,
		TimeoutRetries:       int32(min(timeoutRetries, math.MaxInt32)),
	}
	if len(rec.Report.Rejected) > 0 {
		out.Rejected = make(map[string]int32, len(rec.Report.Rejected))
		for reason, n := range rec.Report.Rejected {
			out.Rejected[reason] = int32(min(n, math.MaxInt32))
		}
	}
	for _, c := range rec.Observed {
		if !slices.Contains(out.ObservedModels, c.Model) && c.Model != "" {
			out.ObservedModels = append(out.ObservedModels, c.Model)
		}
		if !slices.Contains(out.ObservedDeployments, c.Deployment) && c.Deployment != "" {
			out.ObservedDeployments = append(out.ObservedDeployments, c.Deployment)
		}
	}
	slices.Sort(out.ObservedModels)
	slices.Sort(out.ObservedDeployments)
	return out
}
