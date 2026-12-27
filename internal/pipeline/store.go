package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/complytime-labs/crosscodex/internal/analysis"
	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

type Store interface {
	CreateJob(ctx context.Context, job *Job) error
	GetJob(ctx context.Context, jobID string) (*Job, error)
	ListJobs(ctx context.Context, tenantID string, filter JobFilter) ([]*Job, int64, error)
	// UpdateJobStatus records jobErr's text as the job's error_message,
	// which GetJob and ListJobs return to the tenant: callers pass a
	// tenantFailure.
	UpdateJobStatus(ctx context.Context, jobID string, status JobStatus, jobErr error) error
	CreateStages(ctx context.Context, jobID string, stageNames []string) error
	UpdateStageStatus(ctx context.Context, jobID, stageName string, status StageStatus) error
	// UpdateStageError records stageErr's text as the stage's error_message,
	// which GetJob and ListJobs return to the tenant: callers pass a
	// tenantFailure, or text built only from one.
	UpdateStageError(ctx context.Context, jobID, stageName string, stageErr error) error
	// SetStagePanelRecord stores the JSON record of the stage's panel
	// diversity check (Stage.PanelRecord), so a resumed job still shows it.
	SetStagePanelRecord(ctx context.Context, jobID, stageName, record string) error
	GetStages(ctx context.Context, jobID string) ([]*Stage, error)
	// GetStageProgress returns the ctx tenant's stored task progress of the
	// job's stages, keyed by stage name. A stage without a row is absent; a
	// job with none, or another tenant's job, yields an empty map.
	GetStageProgress(ctx context.Context, jobID string) (map[string]StageProgress, error)
	ResetStagesFrom(ctx context.Context, jobID, fromStage string, allStages []string) error
	GetResumableJobs(ctx context.Context) ([]*Job, error)

	// CompleteAnalysisStage persists an analyzer's final result and marks its
	// job_stages row completed in a single transaction — an analyzer must
	// never be marked completed without its result already durably committed,
	// or a resumed job would skip it forever. cacheAttempt is the
	// result-cache attempt that sealed the stage (analysis.MetadataCacheAttempt),
	// stored with the completion; "" stores NULL. stageRecord is the
	// cleaning.StageRecord JSON naming the prompt and models behind the
	// result (Stage.StageRecord), stored the same way; "" stores NULL.
	CompleteAnalysisStage(ctx context.Context, jobID, analyzerName string, resultData []byte, cacheAttempt, stageRecord string) error

	// GetCompletedAnalysisResults loads persisted analyzer outputs for the
	// given job and analyzer names. Used to pre-seed a resumed execution's
	// CompletedOutputs so already-durably-completed analyzers are not
	// re-dispatched after a process restart. Only AnalyzerName and
	// ResultData are populated on each returned Output — Data and Metadata
	// are never persisted (see analyzer.Output's doc comment).
	GetCompletedAnalysisResults(ctx context.Context, jobID string, analyzerNames []string) (map[string]*analyzer.Output, error)

	// JobsCreatedBy returns, sorted, those of jobIDs that user created in
	// the ctx tenant. An empty user created none. GetJob uses it to name
	// only the caller's jobs among those whose results a job reused.
	JobsCreatedBy(ctx context.Context, jobIDs []string, user string) ([]string, error)

	// WriteVoteSummaries upserts vote_summaries rows for the given job's
	// requires/relationship contributions, one row per (source, target,
	// contribution type), with viability=0 pending synthesis's update.
	// Idempotent: a row already present (e.g. from a prior process
	// invocation before a restart) is left untouched.
	WriteVoteSummaries(ctx context.Context, tenantID, jobID string, pairs []VoteSummaryPair) error
}

type PGStore struct {
	db       db.TenantConnection
	systemDB db.Pool
	tracer   trace.Tracer
	// logger receives what a read withholds from its caller.
	logger *slog.Logger

	queryCounter metric.Int64Counter
	queryLatency metric.Float64Histogram
}

type PGStoreOption func(*PGStore)

func WithStoreTelemetry(tp trace.TracerProvider, mp metric.MeterProvider) PGStoreOption {
	return func(s *PGStore) {
		if tp != nil {
			s.tracer = tp.Tracer("crosscodex/internal/pipeline")
		}
		if mp != nil {
			meter := mp.Meter("crosscodex")
			s.queryCounter, _ = meter.Int64Counter("pipeline.store.queries.total",
				metric.WithDescription("Total pipeline store queries"))
			s.queryLatency, _ = meter.Float64Histogram("pipeline.store.query.duration_ms",
				metric.WithDescription("Pipeline store query duration"))
		}
	}
}

func NewPGStore(conn db.TenantConnection, systemPool db.Pool, opts ...PGStoreOption) *PGStore {
	s := &PGStore{
		db:       conn,
		systemDB: systemPool,
		logger:   slog.Default(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

var _ Store = (*PGStore)(nil)

func (s *PGStore) CreateJob(ctx context.Context, job *Job) error {
	if err := tenant.ValidateTenantID(job.TenantID); err != nil {
		return fmt.Errorf("PGStore.CreateJob: %w", err)
	}
	if job.JobID == "" {
		return fmt.Errorf("PGStore.CreateJob: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.create_job")
	defer span.End()

	span.SetAttributes(
		attribute.String("tenant.id", job.TenantID),
		attribute.String("job.id", job.JobID),
	)

	start := time.Now()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateJob: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", job.TenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateJob: setting tenant: %w", err)
	}

	query := `
		INSERT INTO jobs (job_id, tenant_id, status, config, created_by, created_at, updated_at, error_message)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`

	err = tx.Exec(ctx, query, job.JobID, job.TenantID, job.Status, job.Config, job.CreatedBy, job.CreatedAt, job.UpdatedAt, job.ErrorMessage)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateJob: insert failed: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateJob: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "create_job")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "create_job")))
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (s *PGStore) GetJob(ctx context.Context, jobID string) (*Job, error) {
	if jobID == "" {
		return nil, fmt.Errorf("PGStore.GetJob: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.get_job")
	defer span.End()

	span.SetAttributes(attribute.String("job.id", jobID))

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetJob: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetJob: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetJob: setting tenant: %w", err)
	}

	query := `
		SELECT job_id, tenant_id, status, config, created_by, created_at, updated_at, error_message, error_class
		FROM jobs
		WHERE job_id = $1 AND tenant_id = $2
	`

	row := tx.QueryRow(ctx, query, jobID, tenantID)

	var job Job
	err = row.Scan(&job.JobID, &job.TenantID, &job.Status, &job.Config, &job.CreatedBy, &job.CreatedAt, &job.UpdatedAt, &job.ErrorMessage, &job.ErrorClass)
	if err != nil {
		if err == sql.ErrNoRows {
			span.SetStatus(codes.Error, "not found")
			return nil, ErrNotFound
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetJob: scan failed: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetJob: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "get_job")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "get_job")))
	}

	span.SetStatus(codes.Ok, "")
	return &job, nil
}

func (s *PGStore) ListJobs(ctx context.Context, tenantID string, filter JobFilter) ([]*Job, int64, error) {
	if err := tenant.ValidateTenantID(tenantID); err != nil {
		return nil, 0, fmt.Errorf("PGStore.ListJobs: %w", err)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.list_jobs")
	defer span.End()

	span.SetAttributes(attribute.String("tenant.id", tenantID))

	start := time.Now()

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, 0, fmt.Errorf("PGStore.ListJobs: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, 0, fmt.Errorf("PGStore.ListJobs: setting tenant: %w", err)
	}

	// Build query with optional status filter
	countQuery := "SELECT COUNT(*) FROM jobs WHERE tenant_id = $1"
	listQuery := "SELECT job_id, tenant_id, status, config, created_by, created_at, updated_at, error_message, error_class FROM jobs WHERE tenant_id = $1"
	args := []interface{}{tenantID}

	if filter.Status != "" {
		countQuery += " AND status = $2"
		listQuery += " AND status = $2"
		args = append(args, filter.Status)
	}

	// Get total count
	row := tx.QueryRow(ctx, countQuery, args...)
	var total int64
	if err := row.Scan(&total); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, 0, fmt.Errorf("PGStore.ListJobs: count failed: %w", err)
	}

	// Apply pagination
	listQuery += " ORDER BY created_at DESC"
	if filter.Limit > 0 {
		listQuery += fmt.Sprintf(" LIMIT %d", filter.Limit)
	}
	if filter.Offset > 0 {
		listQuery += fmt.Sprintf(" OFFSET %d", filter.Offset)
	}

	rows, err := tx.Query(ctx, listQuery, args...)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, 0, fmt.Errorf("PGStore.ListJobs: query failed: %w", err)
	}
	defer rows.Close()

	var jobs []*Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.JobID, &job.TenantID, &job.Status, &job.Config, &job.CreatedBy, &job.CreatedAt, &job.UpdatedAt, &job.ErrorMessage, &job.ErrorClass); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, 0, fmt.Errorf("PGStore.ListJobs: scan failed: %w", err)
		}
		jobs = append(jobs, &job)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, 0, fmt.Errorf("PGStore.ListJobs: rows error: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, 0, fmt.Errorf("PGStore.ListJobs: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "list_jobs")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "list_jobs")))
	}

	span.SetStatus(codes.Ok, "")
	return jobs, total, nil
}

func (s *PGStore) UpdateJobStatus(ctx context.Context, jobID string, status JobStatus, jobErr error) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.UpdateJobStatus: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.update_job_status")
	defer span.End()

	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("status", string(status)),
	)

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateJobStatus: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateJobStatus: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateJobStatus: setting tenant: %w", err)
	}

	errorMessage := ""
	if jobErr != nil {
		errorMessage = jobErr.Error()
	}

	query := `
		UPDATE jobs
		SET status = $1, updated_at = $2, error_message = $3, error_class = $4
		WHERE job_id = $5 AND tenant_id = $6
	`

	err = tx.Exec(ctx, query, status, time.Now(), errorMessage, string(ClassifyJobError(jobErr)), jobID, tenantID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateJobStatus: update failed: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateJobStatus: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "update_job_status")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "update_job_status")))
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (s *PGStore) CreateStages(ctx context.Context, jobID string, stageNames []string) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.CreateStages: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.create_stages")
	defer span.End()

	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.Int("stage.count", len(stageNames)),
	)

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateStages: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateStages: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateStages: setting tenant: %w", err)
	}

	query := `
		INSERT INTO job_stages (job_id, stage_name, status, tenant_id)
		VALUES ($1, $2, $3, $4)
	`

	for _, stageName := range stageNames {
		if err := tx.Exec(ctx, query, jobID, stageName, StageStatusPending, tenantID); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return fmt.Errorf("PGStore.CreateStages: insert stage %s failed: %w", stageName, err)
		}
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CreateStages: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "create_stages")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "create_stages")))
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (s *PGStore) UpdateStageStatus(ctx context.Context, jobID, stageName string, status StageStatus) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.UpdateStageStatus: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.update_stage_status")
	defer span.End()

	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("stage.name", stageName),
		attribute.String("status", string(status)),
	)

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageStatus: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageStatus: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageStatus: setting tenant: %w", err)
	}

	// Set started_at when status is running; set completed_at when completed or failed
	var query string
	switch status {
	case StageStatusRunning:
		query = `
			UPDATE job_stages
			SET status = $1, started_at = $2
			WHERE job_id = $3 AND stage_name = $4 AND tenant_id = $5
		`
		err = tx.Exec(ctx, query, status, time.Now(), jobID, stageName, tenantID)
	case StageStatusCompleted, StageStatusFailed, StageStatusCancelled:
		query = `
			UPDATE job_stages
			SET status = $1, completed_at = $2
			WHERE job_id = $3 AND stage_name = $4 AND tenant_id = $5
		`
		err = tx.Exec(ctx, query, status, time.Now(), jobID, stageName, tenantID)
	default:
		query = `
			UPDATE job_stages
			SET status = $1
			WHERE job_id = $2 AND stage_name = $3 AND tenant_id = $4
		`
		err = tx.Exec(ctx, query, status, jobID, stageName, tenantID)
	}

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageStatus: update failed: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageStatus: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "update_stage_status")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "update_stage_status")))
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (s *PGStore) UpdateStageError(ctx context.Context, jobID, stageName string, stageErr error) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.UpdateStageError: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.update_stage_error")
	defer span.End()

	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("stage.name", stageName),
	)

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageError: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageError: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageError: setting tenant: %w", err)
	}

	errorMessage := ""
	if stageErr != nil {
		errorMessage = stageErr.Error()
	}

	query := `
		UPDATE job_stages
		SET status = $1, error_message = $2, completed_at = $3
		WHERE job_id = $4 AND stage_name = $5 AND tenant_id = $6
	`

	err = tx.Exec(ctx, query, StageStatusFailed, errorMessage, time.Now(), jobID, stageName, tenantID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageError: update failed: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.UpdateStageError: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "update_stage_error")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "update_stage_error")))
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (s *PGStore) SetStagePanelRecord(ctx context.Context, jobID, stageName, record string) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.SetStagePanelRecord: %w", ErrInvalidJobID)
	}
	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.set_stage_panel_record")
	defer span.End()
	span.SetAttributes(attribute.String("job.id", jobID), attribute.String("stage.name", stageName))

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.SetStagePanelRecord: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.SetStagePanelRecord: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.SetStagePanelRecord: setting tenant: %w", err)
	}
	if err := tx.Exec(ctx, `UPDATE job_stages SET panel_record = $1 WHERE job_id = $2 AND stage_name = $3 AND tenant_id = $4`,
		record, jobID, stageName, tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.SetStagePanelRecord: update failed: %w", err)
	}
	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.SetStagePanelRecord: commit failed: %w", err)
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

func (s *PGStore) GetStages(ctx context.Context, jobID string) ([]*Stage, error) {
	if jobID == "" {
		return nil, fmt.Errorf("PGStore.GetStages: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.get_stages")
	defer span.End()

	span.SetAttributes(attribute.String("job.id", jobID))

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStages: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStages: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStages: setting tenant: %w", err)
	}

	query := `
		SELECT job_id, stage_name, status, started_at, completed_at, retry_count, error_message, tenant_id,
			COALESCE(cache_attempt, ''), COALESCE(panel_record, ''), COALESCE(stage_record, '')
		FROM job_stages
		WHERE job_id = $1 AND tenant_id = $2
		ORDER BY stage_name
	`

	rows, err := tx.Query(ctx, query, jobID, tenantID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStages: query failed: %w", err)
	}
	defer rows.Close()

	var stages []*Stage
	for rows.Next() {
		var stage Stage
		if err := rows.Scan(&stage.JobID, &stage.StageName, &stage.Status, &stage.StartedAt, &stage.CompletedAt, &stage.RetryCount, &stage.ErrorMessage, &stage.TenantID, &stage.CacheAttempt, &stage.PanelRecord, &stage.StageRecord); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, fmt.Errorf("PGStore.GetStages: scan failed: %w", err)
		}
		stages = append(stages, &stage)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStages: rows error: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStages: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "get_stages")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "get_stages")))
	}

	span.SetStatus(codes.Ok, "")
	return stages, nil
}

func (s *PGStore) ResetStagesFrom(ctx context.Context, jobID, fromStage string, allStages []string) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.ResetStagesFrom: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.reset_stages_from")
	defer span.End()

	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("from.stage", fromStage),
	)

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.ResetStagesFrom: %w", err)
	}

	// Find index of fromStage in allStages
	fromIndex := -1
	for i, stage := range allStages {
		if stage == fromStage {
			fromIndex = i
			break
		}
	}

	if fromIndex == -1 {
		err := fmt.Errorf("stage %s not found in allStages", fromStage)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.ResetStagesFrom: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.ResetStagesFrom: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.ResetStagesFrom: setting tenant: %w", err)
	}

	query := `
		UPDATE job_stages
		SET status = $1, started_at = NULL, completed_at = NULL, error_message = '', retry_count = retry_count + 1, cache_attempt = NULL, panel_record = NULL, stage_record = NULL
		WHERE job_id = $2 AND stage_name = $3 AND tenant_id = $4
	`

	// A reset stage runs again from scratch, so the progress of its earlier
	// run goes with its status and run status shows no stale counts while the
	// stage waits to start (docs/dev/stage-progress.md, "A stage that runs again").
	clearProgress := `DELETE FROM job_stage_progress WHERE job_id = $1 AND stage_name = $2 AND tenant_id = $3`

	// Reset fromStage and all stages after it
	for i := fromIndex; i < len(allStages); i++ {
		if err := tx.Exec(ctx, query, StageStatusPending, jobID, allStages[i], tenantID); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return fmt.Errorf("PGStore.ResetStagesFrom: reset stage %s failed: %w", allStages[i], err)
		}
		if err := tx.Exec(ctx, clearProgress, jobID, allStages[i], tenantID); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return fmt.Errorf("PGStore.ResetStagesFrom: clearing the progress of stage %s failed: %w", allStages[i], err)
		}
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.ResetStagesFrom: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "reset_stages_from")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "reset_stages_from")))
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (s *PGStore) CompleteAnalysisStage(ctx context.Context, jobID, analyzerName string, resultData []byte, cacheAttempt, stageRecord string) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.CompleteAnalysisStage: %w", ErrInvalidJobID)
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.complete_analysis_stage")
	defer span.End()
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("analyzer.name", analyzerName),
	)

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CompleteAnalysisStage: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CompleteAnalysisStage: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CompleteAnalysisStage: setting tenant: %w", err)
	}

	upsertQuery := `
		INSERT INTO analysis_results (tenant_id, job_id, analyzer_name, result_data)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, job_id, analyzer_name)
		DO UPDATE SET result_data = EXCLUDED.result_data, created_at = NOW()
	`
	if err := tx.Exec(ctx, upsertQuery, tenantID, jobID, analyzerName, resultData); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CompleteAnalysisStage: upserting result: %w", err)
	}

	// The attempt that sealed the stage is stored with its completion, so
	// a later run (and run status) can find its checkpoint.
	var attempt any
	if cacheAttempt != "" {
		attempt = cacheAttempt
	}
	var record any
	if stageRecord != "" {
		record = stageRecord
	}
	stageQuery := `
		UPDATE job_stages
		SET status = $1, completed_at = $2, cache_attempt = $6, stage_record = $7
		WHERE job_id = $3 AND stage_name = $4 AND tenant_id = $5
	`
	if err := tx.Exec(ctx, stageQuery, StageStatusCompleted, time.Now(), jobID, analyzerName, tenantID, attempt, record); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CompleteAnalysisStage: updating stage status: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.CompleteAnalysisStage: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "complete_analysis_stage")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "complete_analysis_stage")))
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

// JobsCreatedBy implements Store.
func (s *PGStore) JobsCreatedBy(ctx context.Context, jobIDs []string, user string) ([]string, error) {
	if user == "" || len(jobIDs) == 0 {
		return nil, nil
	}
	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.jobs_created_by")
	defer span.End()
	span.SetAttributes(attribute.Int("jobs.count", len(jobIDs)))
	start := time.Now()
	fail := func(err error) ([]string, error) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		return fail(fmt.Errorf("PGStore.JobsCreatedBy: %w", err))
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fail(fmt.Errorf("PGStore.JobsCreatedBy: beginning transaction: %w", err))
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		return fail(fmt.Errorf("PGStore.JobsCreatedBy: setting tenant: %w", err))
	}
	rows, err := tx.Query(ctx, `
		SELECT job_id FROM jobs
		WHERE tenant_id = $1 AND created_by = $2 AND job_id = ANY($3::text[])
		ORDER BY job_id
	`, tenantID, user, jobIDs)
	if err != nil {
		return fail(fmt.Errorf("PGStore.JobsCreatedBy: query: %w", err))
	}
	defer rows.Close()
	var owned []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fail(fmt.Errorf("PGStore.JobsCreatedBy: scan: %w", err))
		}
		owned = append(owned, id)
	}
	if err := rows.Err(); err != nil {
		return fail(fmt.Errorf("PGStore.JobsCreatedBy: read rows: %w", err))
	}
	if err := tx.Commit(); err != nil {
		return fail(fmt.Errorf("PGStore.JobsCreatedBy: commit failed: %w", err))
	}

	attrs := metric.WithAttributes(attribute.String("operation", "jobs_created_by"))
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, attrs)
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, time.Since(start).Seconds()*1000, attrs)
	}
	span.SetStatus(codes.Ok, "")
	return owned, nil
}

// GetCompletedAnalysisResults loads persisted analyzer outputs for the given
// job and analyzer names, for pre-seeding a resumed execution's dependency
// gating. Only ResultData survives a restart (Data/Metadata are not
// persisted — see analyzer.Output's doc comment) — callers must tolerate a
// partially-populated Output.
func (s *PGStore) GetCompletedAnalysisResults(ctx context.Context, jobID string, analyzerNames []string) (map[string]*analyzer.Output, error) {
	if jobID == "" {
		return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: %w", ErrInvalidJobID)
	}
	if len(analyzerNames) == 0 {
		return map[string]*analyzer.Output{}, nil
	}

	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.get_completed_analysis_results")
	defer span.End()
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.Int("analyzer.count", len(analyzerNames)),
	)

	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: setting tenant: %w", err)
	}

	// Build a dynamic IN (...) clause, mirroring internal/catalog/store.go's
	// SearchControls pattern. analyzerNames is bounded by the analyzer DAG's
	// size (a handful of names), never user-controlled length.
	placeholders := ""
	args := []interface{}{jobID, tenantID}
	argIndex := 3
	for i, name := range analyzerNames {
		if i > 0 {
			placeholders += ", "
		}
		placeholders += fmt.Sprintf("$%d", argIndex)
		args = append(args, name)
		argIndex++
	}

	query := fmt.Sprintf(`
		SELECT analyzer_name, result_data
		FROM analysis_results
		WHERE job_id = $1 AND tenant_id = $2 AND analyzer_name IN (%s)
	`, placeholders)

	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: query failed: %w", err)
	}
	defer rows.Close()

	outputs := make(map[string]*analyzer.Output, len(analyzerNames))
	for rows.Next() {
		var name string
		var resultData []byte
		if err := rows.Scan(&name, &resultData); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: scan failed: %w", err)
		}
		outputs[name] = &analyzer.Output{AnalyzerName: name, ResultData: resultData}
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: rows error: %w", err)
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetCompletedAnalysisResults: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "get_completed_analysis_results")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "get_completed_analysis_results")))
	}

	span.SetStatus(codes.Ok, "")
	return outputs, nil
}

func (s *PGStore) WriteVoteSummaries(ctx context.Context, tenantID, jobID string, pairs []VoteSummaryPair) error {
	return writeVoteSummaries(ctx, s.db, tenantID, jobID, pairs)
}

func (s *PGStore) GetResumableJobs(ctx context.Context) ([]*Job, error) {
	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.get_resumable_jobs")
	defer span.End()

	start := time.Now()

	// System-level read across tenants on the systemDB pool, with no tenant
	// entered. As app_user, RLS hides every job outside a tenant, so the read
	// goes through the resumable_jobs() definer function: it
	// returns only running jobs, and none of a deleted tenant. The outer
	// ORDER BY is the ordering guarantee; a function's own ORDER BY is not.
	query := `
		SELECT job_id, tenant_id, status, config, created_by, created_at, updated_at, error_message, error_class
		FROM public.resumable_jobs()
		ORDER BY created_at
	`

	rows, err := s.systemDB.Query(ctx, query)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetResumableJobs: query failed: %w", err)
	}
	defer rows.Close()

	var jobs []*Job
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.JobID, &job.TenantID, &job.Status, &job.Config, &job.CreatedBy, &job.CreatedAt, &job.UpdatedAt, &job.ErrorMessage, &job.ErrorClass); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, fmt.Errorf("PGStore.GetResumableJobs: scan failed: %w", err)
		}
		jobs = append(jobs, &job)
	}

	if err := rows.Err(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetResumableJobs: rows error: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "get_resumable_jobs")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "get_resumable_jobs")))
	}

	span.SetStatus(codes.Ok, "")
	return jobs, nil
}

var _ analysis.ProgressStore = (*PGStore)(nil)

// AddStageProgress adds d to the ctx tenant's progress row for the job's
// stage, creating it on the first write: Total replaces the stored total,
// every count is added (tasks_done by Succeeded+Failed), and last_success_at
// and last_waiting_at keep the later of the stored and the delta's time. A
// Replace delta (the first write of a run of the stage) adds to zero and
// compares against no stored time instead, so the row then holds that run's
// counts alone, in one statement that no concurrent delta can interleave.
// The failure breakdown is merged the same way: each (reason, model) count
// is added to the stored one, or to none on Replace. A delta whose
// breakdown breaks its contract is ErrInvalidStageFailures and writes
// nothing. A job the ctx tenant
// does not have is ErrNotFound and writes nothing, so no row ever names
// another tenant's job.
func (s *PGStore) AddStageProgress(ctx context.Context, jobID, stageName string, d analysis.ProgressDelta) error {
	if jobID == "" {
		return fmt.Errorf("PGStore.AddStageProgress: %w", ErrInvalidJobID)
	}
	failures, err := encodeStageFailures(d.Failures, d.Failed)
	if err != nil {
		return fmt.Errorf("PGStore.AddStageProgress: stage %q of job %q: %w", stageName, jobID, err)
	}
	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.add_stage_progress")
	defer span.End()
	span.SetAttributes(attribute.String("job.id", jobID), attribute.String("stage.name", stageName))
	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.AddStageProgress: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.AddStageProgress: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.AddStageProgress: setting tenant: %w", err)
	}

	// The SELECT ... WHERE EXISTS inserts only for a job of this tenant (RLS
	// on jobs hides the others): the foreign key alone would accept another
	// tenant's job ID. failures is merged by unnesting the stored array (none
	// on Replace) and the delta's, and summing the counts per (reason,
	// model). It is stored in the order GetJob returns: count descending,
	// then reason and model in byte order (COLLATE "C", as Go compares).
	query := `
		INSERT INTO job_stage_progress (tenant_id, job_id, stage_name, tasks_total, tasks_done,
			tasks_succeeded, tasks_failed, tasks_retried, tasks_cache_hits, last_success_at, last_waiting_at, failures, updated_at)
		SELECT $1::text, $2::text, $3::text, $4::integer, $5::integer, $6::integer, $7::integer,
			$8::integer, $9::integer, $10::timestamptz, $11::timestamptz, $13::jsonb, now()
		WHERE EXISTS (SELECT 1 FROM jobs WHERE job_id = $2 AND tenant_id = $1)
		ON CONFLICT (tenant_id, job_id, stage_name) DO UPDATE SET
			tasks_total = EXCLUDED.tasks_total,
			tasks_done = CASE WHEN $12::boolean THEN 0 ELSE job_stage_progress.tasks_done END + EXCLUDED.tasks_done,
			tasks_succeeded = CASE WHEN $12::boolean THEN 0 ELSE job_stage_progress.tasks_succeeded END + EXCLUDED.tasks_succeeded,
			tasks_failed = CASE WHEN $12::boolean THEN 0 ELSE job_stage_progress.tasks_failed END + EXCLUDED.tasks_failed,
			tasks_retried = CASE WHEN $12::boolean THEN 0 ELSE job_stage_progress.tasks_retried END + EXCLUDED.tasks_retried,
			tasks_cache_hits = CASE WHEN $12::boolean THEN 0 ELSE job_stage_progress.tasks_cache_hits END + EXCLUDED.tasks_cache_hits,
			last_success_at = GREATEST(CASE WHEN $12::boolean THEN NULL ELSE job_stage_progress.last_success_at END, EXCLUDED.last_success_at),
			last_waiting_at = GREATEST(CASE WHEN $12::boolean THEN NULL ELSE job_stage_progress.last_waiting_at END, EXCLUDED.last_waiting_at),
			failures = (
				SELECT COALESCE(jsonb_agg(jsonb_build_object('reason', f.reason, 'model', f.model, 'count', f.count)
					ORDER BY f.count DESC, f.reason COLLATE "C", f.model COLLATE "C"), '[]'::jsonb)
				FROM (
					SELECT e->>'reason' AS reason, e->>'model' AS model, sum((e->>'count')::integer)::integer AS count
					FROM jsonb_array_elements(CASE WHEN $12::boolean THEN '[]'::jsonb ELSE job_stage_progress.failures END || EXCLUDED.failures) AS e
					GROUP BY e->>'reason', e->>'model'
				) AS f
			),
			updated_at = now()
		RETURNING tenant_id
	`
	var written string
	err = tx.QueryRow(ctx, query, tenantID, jobID, stageName, d.Total, d.Succeeded+d.Failed,
		d.Succeeded, d.Failed, d.Retried, d.CacheHits, d.LastSuccessAt, d.LastWaitingAt, d.Replace, failures).Scan(&written)
	if errors.Is(err, sql.ErrNoRows) {
		span.SetStatus(codes.Error, "job not found")
		return fmt.Errorf("PGStore.AddStageProgress: job %q: %w", jobID, ErrNotFound)
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.AddStageProgress: upsert failed: %w", err)
	}
	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("PGStore.AddStageProgress: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "add_stage_progress")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "add_stage_progress")))
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

// GetStageProgress returns the ctx tenant's stored progress of the job's
// stages, keyed by stage name. A stage without a row is absent; a job with
// none, or another tenant's job, yields an empty map. A stage whose stored
// failure breakdown breaks its contract (ErrInvalidStageFailures) is
// returned with its counts, no breakdown and FailuresUnavailable set, and
// the cause is logged here: an unreadable breakdown degrades the display of
// one stage, it does not make the job's status unreadable.
func (s *PGStore) GetStageProgress(ctx context.Context, jobID string) (map[string]StageProgress, error) {
	if jobID == "" {
		return nil, fmt.Errorf("PGStore.GetStageProgress: %w", ErrInvalidJobID)
	}
	ctx, span := telemetry.StartSpan(s.tracer, ctx, "pipeline.store.get_stage_progress")
	defer span.End()
	span.SetAttributes(attribute.String("job.id", jobID))
	start := time.Now()

	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStageProgress: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStageProgress: beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := tx.Exec(ctx, "SELECT public.enter_tenant($1)", tenantID); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStageProgress: setting tenant: %w", err)
	}

	rows, err := tx.Query(ctx, `
		SELECT stage_name, tasks_total, tasks_done, tasks_succeeded, tasks_failed, tasks_retried,
			tasks_cache_hits, last_success_at, last_waiting_at, failures
		FROM job_stage_progress
		WHERE job_id = $1 AND tenant_id = $2
	`, jobID, tenantID)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStageProgress: query failed: %w", err)
	}
	defer rows.Close()

	out := make(map[string]StageProgress)
	for rows.Next() {
		var name string
		var p StageProgress
		var failures []byte
		if err := rows.Scan(&name, &p.Total, &p.Done, &p.Succeeded, &p.Failed, &p.Retried, &p.CacheHits, &p.LastSuccessAt, &p.LastWaitingAt, &failures); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, fmt.Errorf("PGStore.GetStageProgress: scan failed: %w", err)
		}
		if p.Failures, err = decodeStageFailures(failures, p.Failed); err != nil {
			// Logged once here: the caller sees only FailuresUnavailable.
			s.logger.ErrorContext(ctx, "the stored failure breakdown of a stage could not be read; run status shows the stage's "+
				"failed count without it. An older crosscodexd, which stored no breakdown, wrote the row, or it was changed "+
				"outside crosscodexd; a later run of the stage in the same job (a retry or a resumed job) replaces it",
				"tenant_id", tenantID, "job_id", jobID, "stage", name, "error", err)
			p.FailuresUnavailable = true
		}
		out[name] = p
	}
	if err := rows.Err(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStageProgress: rows error: %w", err)
	}
	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("PGStore.GetStageProgress: commit failed: %w", err)
	}

	elapsed := time.Since(start).Seconds() * 1000
	if s.queryCounter != nil {
		s.queryCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "get_stage_progress")))
	}
	if s.queryLatency != nil {
		s.queryLatency.Record(ctx, elapsed, metric.WithAttributes(attribute.String("operation", "get_stage_progress")))
	}
	span.SetStatus(codes.Ok, "")
	return out, nil
}
