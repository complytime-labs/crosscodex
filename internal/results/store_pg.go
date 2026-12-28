package results

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	analyzerresults "github.com/complytime-labs/crosscodex/pkg/analyzer/results"
	"github.com/complytime-labs/crosscodex/pkg/catalogversion"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/jobconfig"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// jobStatusCompleted mirrors pipeline.JobStatusCompleted
// (internal/pipeline/types.go); internal packages do not import each other.
const jobStatusCompleted = "completed"

// PGStore is the Reader over vote_summaries and analysis_results. Each call
// runs in one transaction on a db.TenantConnection, so row-level security
// confines it to the tenant in ctx, which Filter.TenantID must equal.
type PGStore struct {
	conn     db.TenantConnection
	tracer   trace.Tracer          // optional, nil-safe
	ops      metric.Int64Counter   // optional, nil-safe
	duration metric.Int64Histogram // optional, nil-safe
	// analyzerBytes is the size of the last result_data decoded by an
	// analyzer-stage read; optional, nil-safe.
	analyzerBytes metric.Float64Gauge
}

var _ Reader = (*PGStore)(nil)

// StoreOption configures a PGStore.
type StoreOption func(*PGStore)

// WithStoreTelemetry enables tracing and metrics for the store.
// Either provider may be nil; nil providers are ignored.
func WithStoreTelemetry(tp trace.TracerProvider, mp metric.MeterProvider) StoreOption {
	return func(s *PGStore) {
		if tp != nil {
			s.tracer = tp.Tracer("crosscodex/internal/results")
		}
		if mp != nil {
			meter := mp.Meter("crosscodex")
			s.ops, _ = meter.Int64Counter("results.store.operations.total",
				metric.WithDescription("Results store calls by operation and status (ok or error)"))
			s.duration, _ = meter.Int64Histogram("results.store.operation.duration_ms",
				metric.WithDescription("Results store call duration in milliseconds by operation and status"), metric.WithUnit("ms"))
			s.analyzerBytes, _ = meter.Float64Gauge("results.store.analyzer_result_bytes",
				metric.WithDescription("Size in bytes of the relationship analyzer result_data decoded for the last analyzer-stage read"), metric.WithUnit("By"))
		}
	}
}

// NewPGStore returns a store over conn.
func NewPGStore(conn db.TenantConnection, opts ...StoreOption) *PGStore {
	s := &PGStore{conn: conn}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// observe runs one public method's body in a span named after op, then
// counts and times the call by operation and status.
func (s *PGStore) observe(ctx context.Context, op, tenantID string, fn func(ctx context.Context) error) error {
	ctx, span := telemetry.StartSpan(s.tracer, ctx, "results.store."+op)
	defer span.End()
	span.SetAttributes(attribute.String("tenant.id", tenantID), attribute.String("operation", op))
	start := time.Now()
	err := fn(ctx)
	status := "ok"
	if err != nil {
		status = "error"
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	} else {
		span.SetStatus(codes.Ok, "")
	}
	attrs := metric.WithAttributes(attribute.String("operation", op), attribute.String("status", status))
	if s.ops != nil {
		s.ops.Add(ctx, 1, attrs)
	}
	if s.duration != nil {
		s.duration.Record(ctx, time.Since(start).Milliseconds(), attrs)
	}
	return err
}

// inTx runs fn in one tenant-scoped transaction and commits it when fn
// succeeds. RLS keys off ctx's tenant, so a tenantID that differs from it is
// refused rather than silently reading another tenant's rows.
func (s *PGStore) inTx(ctx context.Context, tenantID string, fn func(tx db.Transaction) error) error {
	ctxTenant, err := tenant.FromContext(ctx)
	if err != nil {
		return fmt.Errorf("results store: %w", err)
	}
	if ctxTenant != tenantID {
		return fmt.Errorf("results store: context tenant %q does not match filter tenant %q", ctxTenant, tenantID)
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("results store: begin: %w", err)
	}
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return errors.Join(err, fmt.Errorf("results store: rollback: %w", rbErr))
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("results store: commit: %w", err)
	}
	return nil
}

// synthesizedSQL pages vote_summaries by (job_id, source_id, target_id).
// Mappings are the relationship contribution only: requires rows are a
// different signal outside the relationship enum (see
// synthesis.ConsensusRequires), and a pair both analyzers reported has one
// row per contribution, so filtering on analyzer_name = $11 (analyzerresults.RelationshipAnalyzer)
// also keeps (job_id, source_id, target_id) unique for the keyset. A named
// job is checked for completion by requireCompleted; the all-jobs path ($2 empty) keeps only rows of completed
// jobs, so in-flight jobs' provisional rows never surface. Real rows sort after the empty cursor
// ("","","") because job_id is never empty.
const synthesizedSQL = `
SELECT job_id, source_id, target_id, consensus, confidence, viability
FROM vote_summaries
WHERE tenant_id = $1
  AND analyzer_name = $11
  AND ($2::text = '' OR job_id = $2)
  AND ($2::text <> '' OR EXISTS (
        SELECT 1 FROM jobs j
        WHERE j.job_id = vote_summaries.job_id AND j.tenant_id = $1 AND j.status = 'completed'))
  AND ($3::text = '' OR source_id = $3 OR target_id = $3)
  AND confidence >= $4::float8
  AND ($5::bool OR viability > 0)
  AND consensus = ANY($6::text[])
  AND (job_id, source_id, target_id) > ($7::text, $8::text, $9::text)
ORDER BY job_id, source_id, target_id
LIMIT $10`

// ListMappings returns one page of mappings for f.
func (s *PGStore) ListMappings(ctx context.Context, f Filter) (Page, error) {
	var page Page
	err := s.observe(ctx, "ListMappings", f.TenantID, func(ctx context.Context) error {
		return s.inTx(ctx, f.TenantID, func(tx db.Transaction) error {
			var analysis *JobAnalysis
			controlKnown := true
			if f.JobID != "" {
				config, err := requireCompleted(ctx, tx, "list mappings", f.TenantID, f.JobID)
				if err != nil {
					return err
				}
				if analysis, err = readAnalysis(ctx, tx, "list mappings", f.TenantID, config); err != nil {
					return err
				}
				if f.ControlID, controlKnown, err = resolveControl(ctx, tx, "list mappings", f.TenantID, analysis, f.ControlID); err != nil {
					return err
				}
			}
			var rows []Mapping
			var err error
			switch f.Stage {
			case StageSynthesized:
				rows, err = listSynthesized(ctx, tx, f)
			case StageAnalyzer:
				rows, err = s.listAnalyzer(ctx, tx, f)
			default:
				err = fmt.Errorf("list mappings: unknown stage %d", f.Stage)
			}
			if err != nil {
				return err
			}
			if !controlKnown && len(rows) == 0 {
				if err := requireControlInJob(ctx, tx, "list mappings", f.TenantID, f.JobID, f.ControlID); err != nil {
					return err
				}
			}
			page = paginate(rows, f.PageSize)
			page.Analysis = analysis
			if err := attachCleaning(ctx, tx, f.TenantID, page.Mappings); err != nil {
				return err
			}
			return nil
		})
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// cleaningSQL picks, for each listed mapping, the latest row of
// mapping_cleaning_states: the one rule for what cleaning and reviewers did to
// a mapping. Ties break on source, then ref_id, so the choice is deterministic.
// The view runs with the caller's row-level security, and tenant_id is
// repeated as the defence-in-depth predicate every query here carries.
const cleaningSQL = `
SELECT DISTINCT ON (job_id, source_id, target_id)
       job_id, source_id, target_id, state, source, ref_id, changed_at, graph_applied
FROM mapping_cleaning_states
WHERE tenant_id = $1
  AND (job_id, source_id, target_id) IN (SELECT * FROM unnest($2::text[], $3::text[], $4::text[]))
ORDER BY job_id, source_id, target_id, changed_at DESC, source, ref_id`

// attachCleaning sets Cleaning on each of mappings that cleaning or a reviewer
// changed, in the transaction that read the page.
func attachCleaning(ctx context.Context, tx db.Transaction, tenantID string, mappings []Mapping) error {
	if len(mappings) == 0 {
		return nil
	}
	jobs := make([]string, len(mappings))
	sources := make([]string, len(mappings))
	targets := make([]string, len(mappings))
	index := make(map[Cursor]int, len(mappings))
	for i, m := range mappings {
		jobs[i], sources[i], targets[i] = m.JobID, m.SourceID, m.TargetID
		index[Cursor{JobID: m.JobID, SourceID: m.SourceID, TargetID: m.TargetID}] = i
	}
	rs, err := tx.Query(ctx, cleaningSQL, tenantID, jobs, sources, targets)
	if err != nil {
		return fmt.Errorf("list mappings: query cleaning states: %w", err)
	}
	for rs.Next() {
		var key Cursor
		var c CleaningState
		if err := rs.Scan(&key.JobID, &key.SourceID, &key.TargetID, &c.State, &c.Source, &c.RefID, &c.ChangedAt, &c.GraphApplied); err != nil {
			return errors.Join(fmt.Errorf("list mappings: scan cleaning state: %w", err), rs.Close())
		}
		if i, ok := index[key]; ok {
			mappings[i].Cleaning = &c
		}
	}
	if err := errors.Join(rs.Err(), rs.Close()); err != nil {
		return fmt.Errorf("list mappings: read cleaning states: %w", err)
	}
	return nil
}

// requireCompleted fails unless jobID names a completed job of the tenant,
// and returns the job's stored config. op prefixes errors.
func requireCompleted(ctx context.Context, tx db.Transaction, op, tenantID, jobID string) ([]byte, error) {
	var status string
	var config []byte
	err := tx.QueryRow(ctx, `SELECT status, config FROM jobs WHERE job_id = $1 AND tenant_id = $2`, jobID, tenantID).Scan(&status, &config)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%s: %w", op, ErrJobNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: read job %s: %w", op, jobID, err)
	}
	if status != jobStatusCompleted {
		return nil, &JobNotCompletedError{JobID: jobID, Status: status}
	}
	return config, nil
}

// readAnalysis describes the catalogs a job's stored config names, or
// returns nil when it names none. Each catalog's name and version are the
// ones the job recorded at creation, so a later re-import under another name
// does not relabel the job; a config stored before snapshots gets the
// catalog's current ones. Whether the tenant still has the catalog comes
// from its current row: one it does not have (deleted, purged, or another
// tenant's) is not imported, and without a recorded label is reported by ID
// only, since RLS and the tenant_id predicate both hide other tenants' rows.
func readAnalysis(ctx context.Context, tx db.Transaction, op, tenantID string, config []byte) (*JobAnalysis, error) {
	cats, ok := jobconfig.ExtractCatalogs(config)
	if !ok {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT catalog_id, name, version, COALESCE(document_slug, ''), COALESCE(version_label, ''), created_at,
		       COALESCE(content_hash, ''), COALESCE(supersedes_catalog_id, '')
		FROM catalogs WHERE tenant_id = $1 AND catalog_id = ANY($2::text[])`,
		tenantID, cats.CatalogIDs())
	if err != nil {
		return nil, fmt.Errorf("%s: read the job's catalogs: %w", op, err)
	}
	found := make(map[string]CatalogSummary, 2)
	for rows.Next() {
		var c CatalogSummary
		var slug, label, contentHash, supersedes string
		var importedAt time.Time
		if err := rows.Scan(&c.ID, &c.Name, &c.Version, &slug, &label, &importedAt, &contentHash, &supersedes); err != nil {
			return nil, errors.Join(fmt.Errorf("%s: scan the job's catalog: %w", op, err), rows.Close())
		}
		if slug != "" {
			c.VersionDisplay = catalogversion.Format(slug, label, importedAt, contentHash)
			c.SupersedesCatalogID = supersedes
		}
		c.Imported = true
		found[c.ID] = c
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("%s: read the job's catalogs: %w", op, err)
	}
	summary := func(id string) CatalogSummary {
		c, ok := found[id]
		if !ok {
			c = CatalogSummary{ID: id}
		}
		if label := cats.LabelOf(id); label.Recorded {
			c.Name, c.Version, c.Snapshot = label.Name, label.Version, true
			c.VersionDisplay, c.SupersedesCatalogID = label.VersionDisplay, label.SupersedesCatalogID
		}
		return c
	}
	return &JobAnalysis{Source: summary(cats.SourceID), Target: summary(cats.TargetID), Bidirectional: cats.Bidirectional}, nil
}

// resolveControl turns a filter's control ID into the stored one: a full
// control ID stays as it is, and the identifier of one control in the job's
// catalogs becomes that control's ID. known is false when neither catalog has
// the control now, which is not yet an error: the job may have judged a
// control that has since been removed (requireControlInJob decides). An empty
// ID, or a job whose config names no catalog, resolves nothing.
func resolveControl(ctx context.Context, tx db.Transaction, op, tenantID string, analysis *JobAnalysis, controlID string) (id string, known bool, err error) {
	if controlID == "" || analysis == nil {
		return controlID, true, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT control_id FROM controls
		WHERE tenant_id = $1 AND catalog_id = ANY($2::text[]) AND (control_id = $3 OR identifier = $3)
		ORDER BY control_id`,
		tenantID, []string{analysis.Source.ID, analysis.Target.ID}, controlID)
	if err != nil {
		return "", false, fmt.Errorf("%s: look up the control: %w", op, err)
	}
	var matches []string
	for rows.Next() {
		var match string
		if err := rows.Scan(&match); err != nil {
			return "", false, errors.Join(fmt.Errorf("%s: scan the control: %w", op, err), rows.Close())
		}
		matches = append(matches, match)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", false, fmt.Errorf("%s: read the control: %w", op, err)
	}
	switch {
	case len(matches) == 0:
		return controlID, false, nil
	case slices.Contains(matches, controlID):
		return controlID, true, nil
	case len(matches) == 1:
		return matches[0], true, nil
	default:
		return "", false, &AmbiguousControlError{ControlID: controlID, Matches: matches}
	}
}

// requireControlInJob fails with an UnknownControlError unless the job
// compared or judged controlID.
func requireControlInJob(ctx context.Context, tx db.Transaction, op, tenantID, jobID, controlID string) error {
	var found bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM vote_summaries
		               WHERE tenant_id = $1 AND job_id = $2 AND (source_id = $3 OR target_id = $3))
		    OR EXISTS (SELECT 1 FROM relationship_candidates
		               WHERE tenant_id = $1 AND job_id = $2 AND (source_id = $3 OR target_id = $3))`,
		tenantID, jobID, controlID).Scan(&found)
	if err != nil {
		return fmt.Errorf("%s: look for the control in job %s: %w", op, jobID, err)
	}
	if !found {
		return &UnknownControlError{JobID: jobID, ControlID: controlID}
	}
	return nil
}

// candidatesSQL pages relationship_candidates by (job_id, source_id,
// target_id). The job is checked for completion by requireCompleted. Real rows
// sort after the empty cursor ("","","") because job_id is never empty.
const candidatesSQL = `
SELECT job_id, source_id, target_id, similarity_score, provenance
FROM relationship_candidates
WHERE tenant_id = $1
  AND job_id = $2
  AND ($3::text = '' OR source_id = $3 OR target_id = $3)
  AND (job_id, source_id, target_id) > ($4::text, $5::text, $6::text)
ORDER BY job_id, source_id, target_id
LIMIT $7`

// ListCandidates returns one page of the relationship candidates of f.JobID.
// A row whose provenance cannot be decoded fails the whole page with
// ErrCorruptProvenance rather than being skipped: a caller scoring
// candidate quality would otherwise report on a silently partial set.
func (s *PGStore) ListCandidates(ctx context.Context, f CandidateFilter) (CandidatePage, error) {
	var page CandidatePage
	err := s.observe(ctx, "ListCandidates", f.TenantID, func(ctx context.Context) error {
		return s.inTx(ctx, f.TenantID, func(tx db.Transaction) error {
			config, err := requireCompleted(ctx, tx, "list candidates", f.TenantID, f.JobID)
			if err != nil {
				return err
			}
			if page.Analysis, err = readAnalysis(ctx, tx, "list candidates", f.TenantID, config); err != nil {
				return err
			}
			var controlKnown bool
			if f.ControlID, controlKnown, err = resolveControl(ctx, tx, "list candidates", f.TenantID, page.Analysis, f.ControlID); err != nil {
				return err
			}
			rows, err := listCandidateRows(ctx, tx, f)
			if err != nil {
				return err
			}
			if !controlKnown && len(rows) == 0 {
				if err := requireControlInJob(ctx, tx, "list candidates", f.TenantID, f.JobID, f.ControlID); err != nil {
					return err
				}
			}
			page.Candidates = rows
			if len(rows) > f.PageSize {
				page.Candidates = rows[:f.PageSize]
				last := page.Candidates[f.PageSize-1]
				page.Next = &Cursor{JobID: last.JobID, SourceID: last.SourceID, TargetID: last.TargetID}
			}
			return nil
		})
	})
	if err != nil {
		return CandidatePage{}, err
	}
	return page, nil
}

// listCandidateRows fetches up to f.PageSize+1 candidates; the extra row
// tells ListCandidates another page exists.
func listCandidateRows(ctx context.Context, tx db.Transaction, f CandidateFilter) ([]Candidate, error) {
	after := Cursor{}
	if f.After != nil {
		after = *f.After
	}
	rs, err := tx.Query(ctx, candidatesSQL, f.TenantID, f.JobID, f.ControlID, after.JobID, after.SourceID, after.TargetID, f.PageSize+1)
	if err != nil {
		return nil, fmt.Errorf("list candidates: query relationship candidates: %w", err)
	}
	var out []Candidate
	for rs.Next() {
		var c Candidate
		var provenance []byte
		if err := rs.Scan(&c.JobID, &c.SourceID, &c.TargetID, &c.Similarity, &provenance); err != nil {
			return nil, errors.Join(fmt.Errorf("list candidates: scan relationship candidate: %w", err), rs.Close())
		}
		if c.Contributions, err = decodeContributions(provenance); err != nil {
			return nil, errors.Join(fmt.Errorf("list candidates: job %s pair %s -> %s: %w; re-run the job or ask an operator to inspect its relationship_candidates row", c.JobID, c.SourceID, c.TargetID, err), rs.Close())
		}
		out = append(out, c)
	}
	if err := errors.Join(rs.Err(), rs.Close()); err != nil {
		return nil, fmt.Errorf("list candidates: read relationship candidates: %w", err)
	}
	return out, nil
}

// paginate trims rows fetched with one extra row to size and sets Next to
// the last kept row when the extra row proves another page exists.
func paginate(rows []Mapping, size int) Page {
	if len(rows) <= size {
		return Page{Mappings: rows}
	}
	rows = rows[:size]
	last := rows[size-1]
	return Page{Mappings: rows, Next: &Cursor{JobID: last.JobID, SourceID: last.SourceID, TargetID: last.TargetID}}
}

func listSynthesized(ctx context.Context, tx db.Transaction, f Filter) ([]Mapping, error) {
	after := Cursor{}
	if f.After != nil {
		after = *f.After
	}
	rs, err := tx.Query(ctx, synthesizedSQL, f.TenantID, f.JobID, f.ControlID, f.MinConfidence, f.IncludeNonViable,
		f.RelationshipTypes, after.JobID, after.SourceID, after.TargetID, f.PageSize+1, analyzerresults.RelationshipAnalyzer)
	if err != nil {
		return nil, fmt.Errorf("list mappings: query vote summaries: %w", err)
	}
	var out []Mapping
	for rs.Next() {
		m := Mapping{HasViability: true}
		if err := rs.Scan(&m.JobID, &m.SourceID, &m.TargetID, &m.RelationshipType, &m.Confidence, &m.Viability); err != nil {
			return nil, errors.Join(fmt.Errorf("list mappings: scan vote summary: %w", err), rs.Close())
		}
		out = append(out, m)
	}
	if err := errors.Join(rs.Err(), rs.Close()); err != nil {
		return nil, fmt.Errorf("list mappings: read vote summaries: %w", err)
	}
	return out, nil
}

// listAnalyzer decodes the relationship analyzer's result_data for f.JobID.
// The result is one JSON document, not rows, so every analyzer-stage page
// fetches and decodes the job's whole result_data: walking N pages costs N
// decodes. s.analyzerBytes reports the size of the last document decoded.
// When the job ran the critique stage, each mapping carries its relationship
// critique, the pairs it vetoed are left out unless f.IncludeVetoed, and the
// pairs it rejected without veto are left out when f.ExcludeRejected.
func (s *PGStore) listAnalyzer(ctx context.Context, tx db.Transaction, f Filter) ([]Mapping, error) {
	if f.JobID == "" {
		return nil, errors.New("list mappings: the analyzer stage needs a job ID; pass a job ID or request the synthesized stage")
	}
	var data []byte
	err := tx.QueryRow(ctx, `SELECT result_data FROM analysis_results
		WHERE tenant_id = $1 AND job_id = $2 AND analyzer_name = $3`, f.TenantID, f.JobID, analyzerresults.RelationshipAnalyzer).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // the relationship analyzer may be disabled for the job
	}
	if err != nil {
		return nil, fmt.Errorf("list mappings: read %s result of job %s: %w", analyzerresults.RelationshipAnalyzer, f.JobID, err)
	}
	if s.analyzerBytes != nil {
		s.analyzerBytes.Record(ctx, float64(len(data)))
	}
	var matches []analyzerresults.SemanticMatchResult
	if err := json.Unmarshal(data, &matches); err != nil {
		return nil, fmt.Errorf("list mappings: decode %s result of job %s: %w", analyzerresults.RelationshipAnalyzer, f.JobID, err)
	}
	var critiqueData []byte
	var crit []analyzerresults.CritiqueResult
	err = tx.QueryRow(ctx, `SELECT result_data FROM analysis_results
		WHERE tenant_id = $1 AND job_id = $2 AND analyzer_name = $3`, f.TenantID, f.JobID, analyzerresults.CritiqueAnalyzer).Scan(&critiqueData)
	switch {
	case errors.Is(err, sql.ErrNoRows): // the job ran no critique
	case err != nil:
		return nil, fmt.Errorf("list mappings: read %s result of job %s: %w", analyzerresults.CritiqueAnalyzer, f.JobID, err)
	default:
		// The counts reach the API as int32 (pb.MappingCritique);
		// DecodeCritique refuses one that does not fit.
		if crit, err = analyzerresults.DecodeCritique(critiqueData, f.JobID); err != nil {
			return nil, fmt.Errorf("list mappings: the critique's vetoes cannot be applied; re-run the job or ask an operator to inspect its analysis_results row: %w", err)
		}
	}
	verdicts := analyzerresults.Apply(analyzerresults.RelationshipAnalyzer, crit)
	var out []Mapping
	for _, m := range matches {
		if m.Confidence < f.MinConfidence || !slices.Contains(f.RelationshipTypes, m.RelationshipType) {
			continue
		}
		if f.ControlID != "" && m.SourceID != f.ControlID && m.TargetID != f.ControlID {
			continue
		}
		if !f.IncludeVetoed && verdicts.Vetoed(m.SourceID, m.TargetID) {
			continue
		}
		c, critiqued := verdicts.Result(m.SourceID, m.TargetID)
		if critiqued && f.ExcludeRejected && c.Outcome == analyzerresults.CritiqueRejected {
			continue
		}
		mapping := Mapping{JobID: f.JobID, SourceID: m.SourceID, TargetID: m.TargetID,
			RelationshipType: m.RelationshipType, Confidence: m.Confidence}
		if critiqued {
			mapping.Critique = &c
		}
		out = append(out, mapping)
	}
	slices.SortFunc(out, func(a, b Mapping) int { return compareKey(a, b.JobID, b.SourceID, b.TargetID) })
	for i := 1; i < len(out); i++ {
		if out[i-1].SourceID == out[i].SourceID && out[i-1].TargetID == out[i].TargetID {
			return nil, fmt.Errorf("list mappings: %s result of job %s lists the pair %s -> %s more than once; the stored result is corrupt, so re-run the job or ask an operator to inspect its analysis_results row",
				analyzerresults.RelationshipAnalyzer, f.JobID, out[i].SourceID, out[i].TargetID)
		}
	}
	if f.After != nil {
		out = slices.DeleteFunc(out, func(m Mapping) bool {
			return compareKey(m, f.After.JobID, f.After.SourceID, f.After.TargetID) <= 0
		})
	}
	if len(out) > f.PageSize+1 {
		out = out[:f.PageSize+1]
	}
	return out, nil
}

// compareKey orders m against a (job, source, target) tuple by byte order.
// The analyzer stage sorts and filters with it in Go; the synthesized stage
// orders in the database, by the column collation. Each stage's cursor is
// consistent with its own order, but the two orders may differ for IDs that
// collate differently from their bytes, so a cursor is not portable between
// stages. COLLATE "C" in the query would align them but stop the primary key
// index from serving ORDER BY.
func compareKey(m Mapping, jobID, sourceID, targetID string) int {
	if c := strings.Compare(m.JobID, jobID); c != 0 {
		return c
	}
	if c := strings.Compare(m.SourceID, sourceID); c != 0 {
		return c
	}
	return strings.Compare(m.TargetID, targetID)
}
