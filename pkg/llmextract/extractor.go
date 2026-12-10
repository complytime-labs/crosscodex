package llmextract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/prompt"
	"github.com/complytime-labs/crosscodex/pkg/promptsafe"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

const (
	// promptName is the prompt template every chunk renders; its one
	// variable, documentVar, holds the chunk.
	promptName  = "structured-extract"
	documentVar = "document"

	// attempts is how many times one chunk is asked when the model's answer
	// is malformed: the first call and one retry.
	attempts = 2

	// Call outcomes, the "result" attribute of the calls counter.
	resultOK        = "ok"
	resultMalformed = "malformed"
	resultError     = "error"
)

// generatedID matches the ids Extract makes up. A model id of this form is
// refused, so a generated id can never repeat a kept one.
var generatedID = regexp.MustCompile(`^llm-\d+$`)

// auditIDPattern is what Options.AuditID must match: a NATS subject token
// within the job ID length limit.
var auditIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Extractor asks an LLM which elements of a document form which control. It
// is safe for concurrent use.
type Extractor struct {
	llm     llmclient.Client
	prompts prompt.Registry

	tracer   trace.Tracer              // optional, nil-safe
	calls    metric.Int64Counter       // optional, nil-safe
	retries  metric.Int64Counter       // optional, nil-safe
	duration metric.Int64Histogram     // optional, nil-safe
	inFlight metric.Int64UpDownCounter // optional, nil-safe; an up-down counter, not a gauge, so concurrent Adds are atomic
}

// Option configures an Extractor.
type Option func(*Extractor)

// WithTelemetry enables tracing and metrics: a span per Extract, the counter
// crosscodex.catalog.llm_extraction.calls.total{result}, the counter
// crosscodex.catalog.llm_extraction.timeout_retries.total, the histogram
// crosscodex.catalog.llm_extraction.call.duration_ms{result} and the
// in-flight count crosscodex.catalog.llm_extraction.inflight. Either
// provider may be nil; nil providers are ignored. No instrument or span
// carries document text.
func WithTelemetry(tp trace.TracerProvider, mp metric.MeterProvider) Option {
	return func(e *Extractor) {
		if tp != nil {
			e.tracer = tp.Tracer("crosscodex/pkg/llmextract")
		}
		if mp != nil {
			meter := mp.Meter("crosscodex")
			e.calls, _ = meter.Int64Counter("crosscodex.catalog.llm_extraction.calls.total",
				metric.WithDescription("LLM extraction calls by result: ok, malformed (the response was not accepted) or error"))
			e.retries, _ = meter.Int64Counter("crosscodex.catalog.llm_extraction.timeout_retries.total",
				metric.WithDescription("LLM extraction calls re-sent because the previous call for the same chunk timed out (catalog.llm_extraction.timeout_retries)"))
			e.duration, _ = meter.Int64Histogram("crosscodex.catalog.llm_extraction.call.duration_ms",
				metric.WithDescription("LLM extraction call duration in milliseconds, by result"), metric.WithUnit("ms"))
			e.inFlight, _ = meter.Int64UpDownCounter("crosscodex.catalog.llm_extraction.inflight",
				metric.WithDescription("LLM extraction calls in flight"))
		}
	}
}

// New returns an Extractor that calls client and renders the
// "structured-extract" prompt from registry. Both are required.
func New(client llmclient.Client, registry prompt.Registry, opts ...Option) (*Extractor, error) {
	if client == nil {
		return nil, fmt.Errorf("an LLM client is required: %w", ErrInvalidOptions)
	}
	if registry == nil {
		return nil, fmt.Errorf("a prompt registry is required: %w", ErrInvalidOptions)
	}
	e := &Extractor{llm: client, prompts: registry}
	for _, opt := range opts {
		opt(e)
	}
	return e, nil
}

// Prompt returns the identity of the templates Extract renders for this
// ctx: the name and version of the resolved prompt and the hex SHA-256 of its
// system template, user template and few-shot examples before variable
// substitution. A few-shot example loaded from a file or command is hashed as
// its source reference, not its content.
func (e *Extractor) Prompt(ctx context.Context) (Prompt, error) {
	spec, err := e.prompts.Resolve(ctx, promptName)
	if err != nil {
		return Prompt{}, fmt.Errorf("resolving prompt %q: %w", promptName, err)
	}
	h := sha256.New()
	writeField(h, spec.Templates.System)
	writeField(h, spec.Templates.User)
	for _, ex := range spec.FewShot {
		writeField(h, ex.Input)
		writeField(h, ex.Output)
		writeField(h, ex.Source)
	}
	return Prompt{Name: spec.Name, Version: spec.Version, TemplateSHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// validate checks every Options field, naming the catalog.llm_extraction
// setting that feeds it.
func (o Options) validate() error {
	positive := []struct {
		field, setting string
		value          int
	}{
		{"ChunkChars", "chunk_chars", o.ChunkChars},
		{"MaxChunks", "max_chunks", o.MaxChunks},
		{"MaxControlsPerChunk", "max_controls_per_chunk", o.MaxControlsPerChunk},
		{"MaxTokens", "max_tokens", o.MaxTokens},
		{"Concurrency", "concurrency", o.Concurrency},
	}
	for _, f := range positive {
		if f.value <= 0 {
			return fmt.Errorf("option %s is %d but must be positive: set catalog.llm_extraction.%s: %w",
				f.field, f.value, f.setting, ErrInvalidOptions)
		}
	}
	if strings.TrimSpace(o.Model) == "" {
		return fmt.Errorf("option Model is empty but must name an LLM model alias: set catalog.llm_extraction.model: %w", ErrInvalidOptions)
	}
	if !auditIDPattern.MatchString(o.AuditID) {
		return fmt.Errorf("option AuditID is %d bytes and must be 1 to 128 letters, digits, \"-\" or \"_\": it is the job ID the LLM calls are audited under, and without one their results are withheld: %w", len(o.AuditID), ErrInvalidOptions)
	}
	if o.TimeoutRetries < 0 {
		return fmt.Errorf("option TimeoutRetries is %d but must not be negative: set catalog.llm_extraction.timeout_retries: %w", o.TimeoutRetries, ErrInvalidOptions)
	}
	if o.Timeout <= 0 {
		return fmt.Errorf("option Timeout is %s but must be positive: set catalog.llm_extraction.timeout: %w", o.Timeout, ErrInvalidOptions)
	}
	if math.IsNaN(o.Temperature) || o.Temperature < 0 || o.Temperature > 2 {
		return fmt.Errorf("option Temperature is %g but must be between 0 and 2: set catalog.llm_extraction.temperature: %w", o.Temperature, ErrInvalidOptions)
	}
	return nil
}

// chunkOutcome is what one chunk contributed.
type chunkOutcome struct {
	items    []ChunkItem
	rejected map[string]int
	calls    int
	retries  int // calls re-sent after a timeout, of calls
	observed []Call
}

// Extract finds the controls in elements, one LLM call per chunk (see
// Chunk), and returns them in document order. Each Item's Text is the
// referenced elements' original Content: the model only chooses which
// elements belong together (see ParseExtraction).
//
// It fails, with a zero Result, before any LLM call when o is invalid
// (ErrInvalidOptions), ctx has no valid tenant, no element has text
// (ErrNoContent) or the document needs more than o.MaxChunks chunks
// (*TooManyChunksError, matching ErrTooManyChunks). A chunk whose response is
// malformed is asked once more; a second malformed response fails the
// extraction with ErrMalformedResponse. A call that fails with
// llmclient.ErrTimeout while ctx and o.Timeout still allow is sent again, up
// to o.TimeoutRetries times per chunk; past that, or for any other LLM error,
// the extraction fails with that error wrapped. o.Timeout elapsing fails it
// wrapping context.DeadlineExceeded.
// Extraction is all-or-nothing: no failure returns partial items.
//
// A model id that repeats an earlier item's, or has the form of a generated
// id, is replaced like an id the source does not print: "llm-<n>", n being
// the item's 1-based position among all items.
func (e *Extractor) Extract(ctx context.Context, elements []Element, o Options) (_ Result, err error) {
	ctx, span := telemetry.StartSpan(e.tracer, ctx, "llmextract.Extract")
	defer span.End()
	span.SetAttributes(attribute.String("operation", "llm_extraction.extract"), attribute.String("llm.model", o.Model))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
	}()

	if err := o.validate(); err != nil {
		return Result{}, fmt.Errorf("llmextract.Extract: %w", err)
	}
	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("llmextract.Extract: %w", err)
	}
	span.SetAttributes(attribute.String("tenant.id", tenantID))

	chunks := Chunk(elements, o.ChunkChars)
	if len(chunks) == 0 {
		return Result{}, fmt.Errorf("llmextract.Extract: every element is blank: %w", ErrNoContent)
	}
	span.SetAttributes(attribute.Int("llm_extraction.chunks", len(chunks)))
	if len(chunks) > o.MaxChunks {
		return Result{}, fmt.Errorf("llmextract.Extract: %w",
			&TooManyChunksError{Needed: len(chunks), ChunkChars: o.ChunkChars, MaxChunks: o.MaxChunks})
	}

	runCtx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	outcomes := make([]chunkOutcome, len(chunks))
	var group errgroup.Group
	group.SetLimit(o.Concurrency)
	groupCtx, cancelGroup := context.WithCancel(runCtx)
	defer cancelGroup()
	for i := range chunks {
		group.Go(func() error {
			out, err := e.extractChunk(groupCtx, tenantID, o, i, chunks)
			if err != nil {
				cancelGroup()
				return err
			}
			outcomes[i] = out
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("%w after %s (catalog.llm_extraction.timeout): %w: %w", ErrTimeout, o.Timeout, context.DeadlineExceeded, err)
		}
		return Result{}, fmt.Errorf("llmextract.Extract: %w", err)
	}

	result := assemble(chunks, outcomes)
	span.SetAttributes(
		attribute.Int("llm_extraction.calls", result.Report.Calls),
		attribute.Int("llm_extraction.timeout_retries", result.Report.TimeoutRetries),
		attribute.Int("llm_extraction.controls", result.Report.Controls),
		attribute.Int("llm_extraction.unassigned_elements", result.Report.UnassignedElements),
	)
	span.SetStatus(codes.Ok, "")
	slog.InfoContext(ctx, "LLM extraction finished", "tenant_id", tenantID, "chunks", result.Report.Chunks,
		"calls", result.Report.Calls, "timeout_retries", result.Report.TimeoutRetries, "controls", result.Report.Controls,
		"unassigned_elements", result.Report.UnassignedElements, "rejected", result.Report.Rejected)
	return result, nil
}

// CheckItem reports whether item, the position-th (1-based) item of a
// Result, has an ID and title Extract could have given it, where
// firstContent is the Content of the first element it cites: the ID is
// "llm-<position>", or it matches the identifier rule, does not have the
// generated form and is printed in firstContent; the title is cleaned and
// bounded as ParseExtraction leaves it. A caller that stores a Result and
// reads it back uses it to refuse an item a store could have altered. The
// error matches ErrInvalidItem, names the rule and never quotes the item.
func CheckItem(item Item, position int, firstContent string) error {
	switch {
	case item.ID == fmt.Sprintf("llm-%d", position):
	case generatedID.MatchString(item.ID):
		return fmt.Errorf("%w: item %d has an ID of the generated form for another position", ErrInvalidItem, position)
	case !idPattern.MatchString(item.ID):
		return fmt.Errorf("%w: item %d has an ID outside the identifier rule", ErrInvalidItem, position)
	case !strings.Contains(firstContent, item.ID):
		return fmt.Errorf("%w: item %d has an ID not printed in its first element", ErrInvalidItem, position)
	}
	if promptsafe.Display(item.Title, maxTitleBytes) != item.Title {
		return fmt.Errorf("%w: item %d has a title that is not a cleaned title of at most %d bytes", ErrInvalidItem, position, maxTitleBytes)
	}
	return nil
}

// extractChunk asks the model about chunks[i] and parses the answer, asking
// once more when the answer is malformed, and re-sending a call that timed
// out up to o.TimeoutRetries times while ctx allows. A re-send does not use
// up the malformed-answer retry.
func (e *Extractor) extractChunk(ctx context.Context, tenantID string, o Options, i int, chunks [][]Element) (chunkOutcome, error) {
	if err := ctx.Err(); err != nil {
		return chunkOutcome{}, err
	}
	chunk := chunks[i]
	rp, err := e.prompts.Render(ctx, promptName, map[string]string{documentVar: renderDocument(chunk, o.ChunkChars)})
	if err != nil {
		return chunkOutcome{}, fmt.Errorf("rendering prompt %q: %w", promptName, err)
	}
	messages := make([]llmclient.ChatMessage, len(rp.Messages))
	for j, m := range rp.Messages {
		messages[j] = llmclient.ChatMessage{Role: m.Role, Content: m.Content}
	}

	var out chunkOutcome
	var parseErr error
	for attempt := 0; attempt < attempts; {
		temperature := o.Temperature
		req := &llmclient.CompletionRequest{
			Model: o.Model, Messages: messages, MaxTokens: o.MaxTokens, Temperature: &temperature,
			TenantID: tenantID, JobID: o.AuditID, PromptName: rp.Name, PromptVersion: rp.Version,
		}
		resp, err := e.complete(ctx, req)
		out.calls++
		if errors.Is(err, llmclient.ErrTimeout) && ctx.Err() == nil && out.retries < o.TimeoutRetries {
			out.retries++
			if e.retries != nil {
				e.retries.Add(ctx, 1)
			}
			slog.WarnContext(ctx, "LLM extraction call timed out; sending it again (catalog.llm_extraction.timeout_retries)",
				"tenant_id", tenantID, "chunk", i+1, "chunks", len(chunks), "retry", out.retries, "timeout_retries", o.TimeoutRetries)
			continue
		}
		if err != nil {
			return chunkOutcome{}, fmt.Errorf("LLM call for chunk %d of %d: %w", i+1, len(chunks), err)
		}
		attempt++
		if observed := (Call{Model: resp.Model, Deployment: resp.Deployment}); observed != (Call{}) {
			out.observed = append(out.observed, observed)
		}
		content := ""
		if len(resp.Choices) > 0 {
			content = resp.Choices[0].Message.Content
		}
		out.items, out.rejected, parseErr = ParseExtraction(content, chunk, o.MaxControlsPerChunk)
		if parseErr == nil {
			e.recordCall(ctx, resultOK)
			return out, nil
		}
		e.recordCall(ctx, resultMalformed)
	}
	return chunkOutcome{}, fmt.Errorf("chunk %d of %d: the model answered with a malformed response %d times; try again or choose a model that follows the format: %w",
		i+1, len(chunks), attempts, parseErr)
}

// complete makes one LLM call and records its in-flight count, duration and,
// for a failure, its result. A success is recorded by the caller once the
// answer is parsed.
func (e *Extractor) complete(ctx context.Context, req *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
	if e.inFlight != nil {
		e.inFlight.Add(ctx, 1)
		defer e.inFlight.Add(ctx, -1)
	}
	start := time.Now()
	resp, err := e.llm.Complete(ctx, req)
	if err == nil {
		err = llmclient.CheckAnswered(req, resp)
	}
	if err != nil {
		e.recordCall(ctx, resultError)
	}
	if e.duration != nil {
		e.duration.Record(ctx, time.Since(start).Milliseconds())
	}
	return resp, err
}

// recordCall counts one finished call under result.
func (e *Extractor) recordCall(ctx context.Context, result string) {
	if e.calls != nil {
		e.calls.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	}
}

// renderDocument renders chunk as the prompt's <document>: chunk-local ids
// e1..eN, never the source Refs, and each content cleaned and entity-escaped
// by promptsafe.Text, so that no content can close an <element> or
// <document> tag.
func renderDocument(chunk []Element, chunkChars int) string {
	var b strings.Builder
	b.WriteString("<document>\n")
	for i, el := range chunk {
		fmt.Fprintf(&b, "<element id=\"e%d\">%s</element>\n", i+1, promptsafe.Text(el.Content, chunkChars))
	}
	b.WriteString("</document>")
	return b.String()
}

// assemble joins the chunks' accepted entries, in document order, into
// items and totals the report.
func assemble(chunks [][]Element, outcomes []chunkOutcome) Result {
	report := Report{Chunks: len(chunks), Rejected: map[string]int{}}
	var items []Item
	seen := map[string]bool{}
	var observed []Call
	assigned, total := 0, 0
	for i, out := range outcomes {
		chunk := chunks[i]
		total += len(chunk)
		report.Calls += out.calls
		report.TimeoutRetries += out.retries
		for reason, n := range out.rejected {
			report.Rejected[reason] += n
		}
		observed = append(observed, out.observed...)
		if len(out.items) == 0 {
			report.ChunksWithoutControls++
		}
		for _, it := range out.items {
			id := it.ID
			switch {
			case id == "":
			case generatedID.MatchString(id):
				report.Rejected[RejectReservedID]++
				id = ""
			case seen[id]:
				report.Rejected[RejectDuplicateID]++
				id = ""
			default:
				seen[id] = true
			}
			if id == "" {
				id = fmt.Sprintf("llm-%d", len(items)+1)
			}
			texts := make([]string, 0, it.End-it.Start)
			refs := make([]string, 0, it.End-it.Start)
			for _, el := range chunk[it.Start:it.End] {
				texts = append(texts, el.Content)
				refs = append(refs, el.Ref)
			}
			assigned += it.End - it.Start
			items = append(items, Item{ID: id, Title: it.Title, Text: strings.Join(texts, "\n"), Refs: refs})
		}
	}
	slices.SortFunc(observed, func(a, b Call) int {
		return strings.Compare(a.Model+"\x00"+a.Deployment, b.Model+"\x00"+b.Deployment)
	})
	report.Observed = slices.Compact(observed)
	report.Controls = len(items)
	report.UnassignedElements = total - assigned
	return Result{Items: items, Report: report}
}
