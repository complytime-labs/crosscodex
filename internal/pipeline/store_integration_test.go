//go:build integration

package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	_ "github.com/jackc/pgx/v5/stdlib"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/analysis"
	"github.com/complytime-labs/crosscodex/internal/pipeline"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
	"github.com/google/uuid"
)

// assertJSONEqual compares two JSON payloads for semantic equality,
// tolerating the whitespace normalization Postgres's JSONB type applies on
// write (e.g. `{"a":1}` is read back as `{"a": 1}`). Offset 1 so a failure
// here is reported at the caller's line.
func assertJSONEqual(label string, got, want []byte) {
	var gotVal, wantVal any
	ExpectWithOffset(1, json.Unmarshal(got, &gotVal)).To(Succeed(), "%s: unmarshaling got JSON failed", label)
	ExpectWithOffset(1, json.Unmarshal(want, &wantVal)).To(Succeed(), "%s: unmarshaling want JSON failed", label)
	ExpectWithOffset(1, gotVal).To(Equal(wantVal), "%s result_data: got %s, want %s", label, got, want)
}

// setupPGStore opens the shared integration database (pipeline.OpenIntegrationDB),
// provisions a unique tenant, and returns a tenant-scoped context.
// The store's tenant and system pools are both app_user, as crosscodexd wires
// them; the superuser pool is returned only for seeding and verification.
// Pools are closed via DeferCleanup. Skips when TEST_DATABASE_DSN is unset.
func setupPGStore() (*pipeline.PGStore, db.Pool, string, context.Context) {
	ctx := context.Background()

	suPool, appPool, tenantConn := pipeline.OpenIntegrationDB(ctx, 2)

	tenantID := fmt.Sprintf("pipeline-it-%s", uuid.New().String())
	ExpectWithOffset(1, db.EnsureTenant(ctx, suPool, tenantID, "pipeline-it")).To(Succeed(), "failed to ensure tenant")

	ctx, err := tenant.WithTenant(ctx, tenantID)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "failed to set tenant context")

	return pipeline.NewPGStore(tenantConn, appPool), suPool, tenantID, ctx
}

// newITJob builds a valid pending Job for the given tenant.
func newITJob(tenantID string) *pipeline.Job {
	now := time.Now().UTC()
	return &pipeline.Job{
		JobID:     uuid.New().String(),
		TenantID:  tenantID,
		Status:    pipeline.JobStatusPending,
		Config:    []byte(`{}`),
		CreatedBy: "integration-test",
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// stagesByName indexes stages by StageName for assertion.
func stagesByName(stages []*pipeline.Stage) map[string]*pipeline.Stage {
	m := make(map[string]*pipeline.Stage, len(stages))
	for _, s := range stages {
		m[s.StageName] = s
	}
	return m
}

var _ = Describe("PGStore integration", func() {
	It("creates a job and round-trips it via GetJob", func() {
		store, _, tenantID, ctx := setupPGStore()

		now := time.Now().UTC()
		job := &pipeline.Job{
			JobID:     uuid.New().String(),
			TenantID:  tenantID,
			Status:    pipeline.JobStatusPending,
			Config:    []byte(`{}`),
			CreatedBy: "integration-test",
			CreatedAt: now,
			UpdatedAt: now,
		}

		Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob failed")

		got, err := store.GetJob(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred(), "GetJob failed")
		Expect(got.JobID).To(Equal(job.JobID), "JobID mismatch")
		Expect(got.TenantID).To(Equal(job.TenantID), "TenantID mismatch")
		Expect(got.Status).To(Equal(job.Status), "Status mismatch")
	})

	It("stores the class of a job's failure with it, and clears it when the job runs again", func() {
		store, _, tenantID, ctx := setupPGStore()
		now := time.Now().UTC()
		job := &pipeline.Job{
			JobID: uuid.New().String(), TenantID: tenantID, Status: pipeline.JobStatusRunning,
			Config: []byte(`{}`), CreatedBy: "integration-test", CreatedAt: now, UpdatedAt: now,
		}
		Expect(store.CreateJob(ctx, job)).To(Succeed())
		Expect(store.UpdateJobStatus(ctx, job.JobID, pipeline.JobStatusFailed,
			fmt.Errorf("job %s: %w", job.JobID, pipeline.ErrAttestationInvalid))).To(Succeed())

		got, err := store.GetJob(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.ErrorClass).To(Equal(pipeline.JobErrorAttestationInvalid))

		Expect(store.UpdateJobStatus(ctx, job.JobID, pipeline.JobStatusRunning, nil)).To(Succeed())
		got, err = store.GetJob(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.ErrorClass).To(Equal(pipeline.JobErrorRetryable))
	})

	It("returns each job's error class from ListJobs and GetResumableJobs too", func() {
		store, _, tenantID, ctx := setupPGStore()
		now := time.Now().UTC()
		job := &pipeline.Job{
			JobID: uuid.New().String(), TenantID: tenantID, Status: pipeline.JobStatusRunning,
			Config: []byte(`{}`), CreatedBy: "integration-test", CreatedAt: now, UpdatedAt: now,
		}
		Expect(store.CreateJob(ctx, job)).To(Succeed())
		// A running job with a classified error: not a state the pipeline
		// writes, but the column must reach every reader as stored.
		Expect(store.UpdateJobStatus(ctx, job.JobID, pipeline.JobStatusRunning,
			fmt.Errorf("x: %w", pipeline.ErrAnalyzersChanged))).To(Succeed())

		listed, _, err := store.ListJobs(ctx, tenantID, pipeline.JobFilter{})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed).To(ContainElement(And(HaveField("JobID", job.JobID), HaveField("ErrorClass", pipeline.JobErrorAnalyzersChanged))))

		resumable, err := store.GetResumableJobs(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(resumable).To(ContainElement(And(HaveField("JobID", job.JobID), HaveField("ErrorClass", pipeline.JobErrorAnalyzersChanged))))
	})

	It("CompleteAnalysisStage upserts analysis_results and completes the stage", func() {
		store, suPool, tenantID, ctx := setupPGStore()

		now := time.Now().UTC()
		job := &pipeline.Job{
			JobID:     uuid.New().String(),
			TenantID:  tenantID,
			Status:    pipeline.JobStatusPending,
			Config:    []byte(`{}`),
			CreatedBy: "integration-test",
			CreatedAt: now,
			UpdatedAt: now,
		}
		Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob failed")

		stageNames := []string{"requires"}
		Expect(store.CreateStages(ctx, job.JobID, stageNames)).To(Succeed(), "CreateStages failed")

		// First write: upsert an initial result.
		first := []byte(`[{"source_id":"AC-1","target_id":"AC-2","confidence":0.9}]`)
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "requires", first, "", "")).To(Succeed(), "CompleteAnalysisStage (first write) failed")

		// Second write to the same (tenant, job, analyzer) key: must upsert, not duplicate.
		second := []byte(`[{"source_id":"AC-1","target_id":"AC-3","confidence":0.7}]`)
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "requires", second, "", "")).To(Succeed(), "CompleteAnalysisStage (second write) failed")

		// Verify the durably committed row directly. analysis_results has RLS
		// (policy tenant_isolation gates on app.current_tenant), so a raw app_user
		// read outside a tenant-scoped transaction sees nothing. Read as the
		// superuser, which bypasses RLS, to assert the row physically committed
		// with the expected content. The app-role RLS read path is separately
		// exercised by store.GetStages below.
		//
		// Exactly one row survives, and it reflects the second write's content.
		var count int
		row := suPool.QueryRow(ctx,
			"SELECT count(*) FROM analysis_results WHERE tenant_id = $1 AND job_id = $2 AND analyzer_name = $3",
			tenantID, job.JobID, "requires")
		Expect(row.Scan(&count)).To(Succeed(), "counting analysis_results rows failed")
		Expect(count).To(Equal(1), "analysis_results row count (upsert should not duplicate)")

		var data []byte
		row = suPool.QueryRow(ctx,
			"SELECT result_data FROM analysis_results WHERE tenant_id = $1 AND job_id = $2 AND analyzer_name = $3",
			tenantID, job.JobID, "requires")
		Expect(row.Scan(&data)).To(Succeed(), "reading result_data failed")

		var gotResult, wantResult []map[string]any
		Expect(json.Unmarshal(data, &gotResult)).To(Succeed(), "unmarshaling stored result_data failed")
		Expect(json.Unmarshal(second, &wantResult)).To(Succeed(), "unmarshaling expected result_data failed")
		Expect(gotResult).To(Equal(wantResult), "result_data should reflect the second write")

		// The job_stages row must be completed.
		stages, err := store.GetStages(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred(), "GetStages failed")
		Expect(stages).To(HaveLen(1))
		Expect(stages[0].Status).To(Equal(pipeline.StageStatusCompleted), "stage status")
		Expect(stages[0].CompletedAt).NotTo(BeNil(), "stage CompletedAt")
	})

	It("GetCompletedAnalysisResults returns only completed analyzers, scoped per tenant", func() {
		store, suPool, tenantID, ctx := setupPGStore()

		now := time.Now().UTC()
		job := &pipeline.Job{
			JobID:     uuid.New().String(),
			TenantID:  tenantID,
			Status:    pipeline.JobStatusPending,
			Config:    []byte(`{}`),
			CreatedBy: "integration-test",
			CreatedAt: now,
			UpdatedAt: now,
		}
		Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob failed")

		analyzerNames := []string{"classify", "embedding", "requires"}
		Expect(store.CreateStages(ctx, job.JobID, analyzerNames)).To(Succeed(), "CreateStages failed")

		// Complete "classify" and "embedding" with distinct payloads; leave
		// "requires" never completed.
		classifyData := []byte(`{"a":1}`)
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "classify", classifyData, "", "")).To(Succeed(), "CompleteAnalysisStage(classify) failed")
		embeddingData := []byte(`{"b":2}`)
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "embedding", embeddingData, "", "")).To(Succeed(), "CompleteAnalysisStage(embedding) failed")

		// Superset query: includes the never-completed "requires" analyzer.
		// Only the two completed analyzers should come back.
		results, err := store.GetCompletedAnalysisResults(ctx, job.JobID, []string{"classify", "embedding", "requires"})
		Expect(err).NotTo(HaveOccurred(), "GetCompletedAnalysisResults (superset) failed")
		Expect(results).To(HaveLen(2), "want 2 entries (results=%+v)", results)
		_, ok := results["requires"]
		Expect(ok).To(BeFalse(), `"requires" present, want absent (never completed)`)

		classifyResult, ok := results["classify"]
		Expect(ok).To(BeTrue(), `"classify" missing from results`)
		Expect(classifyResult.AnalyzerName).To(Equal("classify"))
		// result_data is stored as JSONB, which normalizes whitespace on write
		// (e.g. `{"a":1}` becomes `{"a": 1}`), so compare parsed values rather
		// than raw bytes — mirrors the CompleteAnalysisStage spec's approach.
		assertJSONEqual("classify", classifyResult.ResultData, classifyData)

		embeddingResult, ok := results["embedding"]
		Expect(ok).To(BeTrue(), `"embedding" missing from results`)
		Expect(embeddingResult.AnalyzerName).To(Equal("embedding"))
		assertJSONEqual("embedding", embeddingResult.ResultData, embeddingData)

		// Subset query: only "classify" requested.
		subsetResults, err := store.GetCompletedAnalysisResults(ctx, job.JobID, []string{"classify"})
		Expect(err).NotTo(HaveOccurred(), "GetCompletedAnalysisResults (subset) failed")
		Expect(subsetResults).To(HaveLen(1), "results=%+v", subsetResults)
		_, ok = subsetResults["classify"]
		Expect(ok).To(BeTrue(), `"classify" missing from results`)

		// Tenant isolation: a second tenant's job and completed analyzer must
		// never surface under the first tenant's context, even when the query
		// deliberately targets the second tenant's job ID and analyzer name.
		tenantID2 := fmt.Sprintf("pipeline-it-%s", uuid.New().String())
		Expect(db.EnsureTenant(ctx, suPool, tenantID2, "pipeline-it-2")).To(Succeed(), "failed to ensure second tenant")
		ctx2, err := tenant.WithTenant(context.Background(), tenantID2)
		Expect(err).NotTo(HaveOccurred(), "failed to set second tenant context")

		job2 := &pipeline.Job{
			JobID:     uuid.New().String(),
			TenantID:  tenantID2,
			Status:    pipeline.JobStatusPending,
			Config:    []byte(`{}`),
			CreatedBy: "integration-test",
			CreatedAt: now,
			UpdatedAt: now,
		}
		Expect(store.CreateJob(ctx2, job2)).To(Succeed(), "CreateJob (tenant 2) failed")
		Expect(store.CreateStages(ctx2, job2.JobID, []string{"classify"})).To(Succeed(), "CreateStages (tenant 2) failed")
		tenant2Data := []byte(`{"c":3}`)
		Expect(store.CompleteAnalysisStage(ctx2, job2.JobID, "classify", tenant2Data, "", "")).To(Succeed(), "CompleteAnalysisStage (tenant 2) failed")

		// Query under tenant 1's context, but with tenant 2's job ID and
		// analyzer name. Tenant isolation must prevent any row from surfacing.
		isolationResults, err := store.GetCompletedAnalysisResults(ctx, job2.JobID, []string{"classify"})
		Expect(err).NotTo(HaveOccurred(), "GetCompletedAnalysisResults (cross-tenant) failed")
		Expect(isolationResults).To(BeEmpty(), "leaked tenant 2 data: %+v", isolationResults)
	})

	It("WriteVoteSummaries writes rows once and leaves them unchanged on retry", func() {
		store, suPool, tenantID, ctx := setupPGStore()

		// vote_summaries.job_id has a foreign key to jobs(job_id), so a job must
		// exist before writing vote_summaries rows.
		now := time.Now().UTC()
		job := &pipeline.Job{
			JobID:     uuid.New().String(),
			TenantID:  tenantID,
			Status:    pipeline.JobStatusPending,
			Config:    []byte(`{}`),
			CreatedBy: "integration-test",
			CreatedAt: now,
			UpdatedAt: now,
		}
		Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob failed")

		pairs := []pipeline.VoteSummaryPair{
			{SourceID: "AC-1", TargetID: "AC-2", Analyzer: "requires", Consensus: "requires", Confidence: 0.9},
			{SourceID: "AC-1", TargetID: "AC-2", Analyzer: "relationship", Consensus: "supports", Confidence: 0.7},
			{SourceID: "AC-3", TargetID: "AC-4", Analyzer: "relationship", Consensus: "supports", Confidence: 0.8},
		}

		// First write: both rows must land with viability=0.
		Expect(store.WriteVoteSummaries(ctx, tenantID, job.JobID, pairs)).To(Succeed(), "WriteVoteSummaries (first write) failed")

		// vote_summaries has RLS (policy tenant_isolation gates on
		// app.current_tenant); read as the superuser, which bypasses RLS, to
		// assert the rows physically committed with the expected content —
		// mirrors the CompleteAnalysisStage spec's readback approach.
		type row struct {
			sourceID, targetID, contributionType, consensus string
			confidence, viability                           float64
		}
		readRows := func() []row {
			rows, err := suPool.Query(ctx,
				"SELECT source_id, target_id, analyzer_name, consensus, confidence, viability FROM vote_summaries WHERE tenant_id = $1 AND job_id = $2 ORDER BY source_id, analyzer_name",
				tenantID, job.JobID)
			ExpectWithOffset(1, err).NotTo(HaveOccurred(), "querying vote_summaries failed")
			defer rows.Close()

			var got []row
			for rows.Next() {
				var r row
				ExpectWithOffset(1, rows.Scan(&r.sourceID, &r.targetID, &r.contributionType, &r.consensus, &r.confidence, &r.viability)).To(Succeed(), "scanning vote_summaries row failed")
				got = append(got, r)
			}
			ExpectWithOffset(1, rows.Err()).NotTo(HaveOccurred(), "iterating vote_summaries rows failed")
			return got
		}

		got := readRows()
		Expect(got).To(HaveLen(3), "vote_summaries row count after first write: one row per contribution (rows=%+v)", got)
		want := []row{
			{sourceID: "AC-1", targetID: "AC-2", contributionType: "relationship", consensus: "supports", confidence: 0.7, viability: 0},
			{sourceID: "AC-1", targetID: "AC-2", contributionType: "requires", consensus: "requires", confidence: 0.9, viability: 0},
			{sourceID: "AC-3", targetID: "AC-4", contributionType: "relationship", consensus: "supports", confidence: 0.8, viability: 0},
		}
		Expect(got).To(Equal(want), "vote_summaries rows after first write")

		// Second write with the same pairs: ON CONFLICT DO NOTHING must leave the
		// existing rows untouched (no error, no duplicates) — this is what makes
		// a resumed job's re-run of the same requires/relationship pass safe
		// against vote_summaries' immutability-on-UPDATE trigger.
		Expect(store.WriteVoteSummaries(ctx, tenantID, job.JobID, pairs)).To(Succeed(), "WriteVoteSummaries (second write, same pairs) failed")

		gotAfterRetry := readRows()
		Expect(gotAfterRetry).To(HaveLen(3), "vote_summaries row count after second write (no duplicates; rows=%+v)", gotAfterRetry)
		Expect(gotAfterRetry).To(Equal(want), "vote_summaries rows after second write must be unchanged")
	})

	It("records the attempt that sealed a completed stage, NULL when none did, and ResetStagesFrom clears it", func() {
		store, suPool, tenantID, ctx := setupPGStore()

		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob failed")
		stageNames := []string{"classify", "embedding", "synthesis"}
		Expect(store.CreateStages(ctx, job.JobID, stageNames)).To(Succeed(), "CreateStages failed")
		attempt := uuid.New().String()
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "classify", []byte(`[]`), attempt, "")).To(Succeed())
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "embedding", []byte(`[]`), "", "")).To(Succeed())

		stages, err := store.GetStages(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		byName := stagesByName(stages)
		Expect(byName["classify"].CacheAttempt).To(Equal(attempt))
		Expect(byName["embedding"].CacheAttempt).To(BeEmpty())
		var isNull bool
		Expect(suPool.QueryRow(ctx, "SELECT cache_attempt IS NULL FROM job_stages WHERE job_id = $1 AND stage_name = 'embedding'",
			job.JobID).Scan(&isNull)).To(Succeed())
		Expect(isNull).To(BeTrue(), "a stage no attempt sealed stores NULL, not an empty attempt")

		Expect(store.ResetStagesFrom(ctx, job.JobID, "classify", stageNames)).To(Succeed())
		stages, err = store.GetStages(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(stagesByName(stages)["classify"].CacheAttempt).To(BeEmpty(), "a reset stage names no completing attempt")
	})

	It("records the stage record of a completed stage, NULL when none, and ResetStagesFrom clears it", func() {
		store, suPool, tenantID, ctx := setupPGStore()

		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob failed")
		stageNames := []string{"classify", "embedding", "synthesis"}
		Expect(store.CreateStages(ctx, job.JobID, stageNames)).To(Succeed(), "CreateStages failed")
		record := `{"prompt_name":"classify","prompt_version":"2","models":{"a":"r1"}}`
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "classify", []byte(`[]`), "", record)).To(Succeed())
		Expect(store.CompleteAnalysisStage(ctx, job.JobID, "embedding", []byte(`[]`), "", "")).To(Succeed())

		stages, err := store.GetStages(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		byName := stagesByName(stages)
		Expect(byName["classify"].StageRecord).To(Equal(record))
		Expect(byName["embedding"].StageRecord).To(BeEmpty())
		var isNull bool
		Expect(suPool.QueryRow(ctx, "SELECT stage_record IS NULL FROM job_stages WHERE job_id = $1 AND stage_name = 'embedding'",
			job.JobID).Scan(&isNull)).To(Succeed())
		Expect(isNull).To(BeTrue(), "a stage with no record stores NULL, not an empty record")

		Expect(store.ResetStagesFrom(ctx, job.JobID, "classify", stageNames)).To(Succeed())
		stages, err = store.GetStages(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(stagesByName(stages)["classify"].StageRecord).To(BeEmpty(), "a reset stage keeps no record of the run it discards")
	})

	It("JobsCreatedBy returns only the given jobs the user created, in the context's tenant, as the restricted role", func() {
		store, suPool, tenantID, ctx := setupPGStore()
		mine, theirs := newITJob(tenantID), newITJob(tenantID)
		mine.CreatedBy, theirs.CreatedBy = "user-a", "user-b"
		Expect(store.CreateJob(ctx, mine)).To(Succeed())
		Expect(store.CreateJob(ctx, theirs)).To(Succeed())

		got, err := store.JobsCreatedBy(ctx, []string{mine.JobID, theirs.JobID, uuid.New().String()}, "user-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]string{mine.JobID}))
		got, err = store.JobsCreatedBy(ctx, []string{mine.JobID, theirs.JobID}, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty(), "an empty user created no job")

		otherTenant := fmt.Sprintf("pipeline-it-%s", uuid.New().String())
		Expect(db.EnsureTenant(ctx, suPool, otherTenant, "pipeline-it-2")).To(Succeed())
		otherCtx, err := tenant.WithTenant(context.Background(), otherTenant)
		Expect(err).NotTo(HaveOccurred())
		got, err = store.JobsCreatedBy(otherCtx, []string{mine.JobID}, "user-a")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty(), "another tenant's job is invisible")
	})

	It("ResetStagesFrom resets the failed stage and all later stages, leaving earlier stages untouched", func() {
		store, _, tenantID, ctx := setupPGStore()

		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob failed")
		stageNames := []string{"classify", "requires", "synthesis", "graph"}
		Expect(store.CreateStages(ctx, job.JobID, stageNames)).To(Succeed(), "CreateStages failed")

		// classify completes; requires fails.
		Expect(store.UpdateStageStatus(ctx, job.JobID, "classify", pipeline.StageStatusCompleted)).To(Succeed(), "UpdateStageStatus(classify, completed) failed")
		Expect(store.UpdateStageError(ctx, job.JobID, "requires", errors.New("boom"))).To(Succeed(), "UpdateStageError failed")

		stages, err := store.GetStages(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred(), "GetStages after UpdateStageError failed")
		byName := stagesByName(stages)
		Expect(byName["requires"].Status).To(Equal(pipeline.StageStatusFailed), "requires status")
		Expect(byName["requires"].ErrorMessage).To(Equal("boom"), "requires error_message")

		// Reset from the failed stage onward.
		Expect(store.ResetStagesFrom(ctx, job.JobID, "requires", stageNames)).To(Succeed(), "ResetStagesFrom failed")

		stages, err = store.GetStages(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred(), "GetStages after ResetStagesFrom failed")
		byName = stagesByName(stages)

		// Earlier stage untouched.
		Expect(byName["classify"].Status).To(Equal(pipeline.StageStatusCompleted), "classify status after reset (untouched)")
		Expect(byName["classify"].RetryCount).To(Equal(0), "classify retry_count after reset (untouched)")
		// fromStage and all later stages reset to pending with incremented retry_count.
		for _, name := range []string{"requires", "synthesis", "graph"} {
			Expect(byName[name].Status).To(Equal(pipeline.StageStatusPending), "%s status after reset", name)
			Expect(byName[name].RetryCount).To(Equal(1), "%s retry_count after reset", name)
			Expect(byName[name].ErrorMessage).To(BeEmpty(), "%s error_message after reset", name)
		}
	})

	// GetResumableJobs runs on the app_user system pool with no tenant
	// entered, so RLS on jobs would hide every row; this proves the
	// resumable_jobs() definer function reaches running jobs across tenants
	// and still fails closed for a deleted tenant.
	It("GetResumableJobs returns every live tenant's running jobs and nothing else", func() {
		store, suPool, tenantA, ctxA := setupPGStore()

		addTenant := func(prefix string) (string, context.Context) {
			id := fmt.Sprintf("%s-%s", prefix, uuid.New().String())
			Expect(db.EnsureTenant(ctxA, suPool, id, prefix)).To(Succeed(), "failed to ensure tenant %s", id)
			ctx, err := tenant.WithTenant(context.Background(), id)
			Expect(err).NotTo(HaveOccurred(), "failed to set tenant context")
			return id, ctx
		}
		createJob := func(ctx context.Context, tenantID string, status pipeline.JobStatus) string {
			job := newITJob(tenantID)
			Expect(store.CreateJob(ctx, job)).To(Succeed(), "CreateJob(%s) failed", status)
			Expect(store.UpdateJobStatus(ctx, job.JobID, status, nil)).To(Succeed(), "UpdateJobStatus(%s) failed", status)
			return job.JobID
		}

		tenantB, ctxB := addTenant("pipeline-rb")
		tenantDeleted, ctxDeleted := addTenant("pipeline-rd")

		runningA := createJob(ctxA, tenantA, pipeline.JobStatusRunning)
		runningB := createJob(ctxB, tenantB, pipeline.JobStatusRunning)
		completedA := createJob(ctxA, tenantA, pipeline.JobStatusCompleted)
		runningDeleted := createJob(ctxDeleted, tenantDeleted, pipeline.JobStatusRunning)

		// Soft-deleted with a superuser UPDATE: delete_tenant needs a signed
		// attestation, and resumable_jobs reads only the row state.
		DeferCleanup(func() {
			_ = suPool.Exec(context.Background(), "UPDATE tenants SET status = 'active', deleted_at = NULL, deleted_by = NULL WHERE tenant_id = $1", tenantDeleted)
		})
		Expect(suPool.Exec(ctxA, "UPDATE tenants SET status = 'deleted', deleted_at = now(), deleted_by = 'test' WHERE tenant_id = $1", tenantDeleted)).To(Succeed())

		jobs, err := store.GetResumableJobs(context.Background())
		Expect(err).NotTo(HaveOccurred(), "GetResumableJobs failed")

		found := map[string]*pipeline.Job{}
		for _, j := range jobs {
			found[j.JobID] = j
			Expect(j.Status).To(Equal(pipeline.JobStatusRunning), "GetResumableJobs returned job %s", j.JobID)
		}
		Expect(found).To(HaveKey(runningA), "GetResumableJobs missing tenant A's running job")
		Expect(found[runningA].TenantID).To(Equal(tenantA))
		Expect(found[runningA].CreatedBy).To(Equal("integration-test"))
		assertJSONEqual("resumed job config", found[runningA].Config, []byte(`{}`))
		Expect(found).To(HaveKey(runningB), "GetResumableJobs missing tenant B's running job")
		Expect(found[runningB].TenantID).To(Equal(tenantB))
		Expect(found).NotTo(HaveKey(completedA), "GetResumableJobs returned a completed job")
		Expect(found).NotTo(HaveKey(runningDeleted), "GetResumableJobs returned a deleted tenant's running job")
	})

	It("ListJobs filters by status and paginates without overlap", func() {
		store, _, tenantID, ctx := setupPGStore()

		// Three completed jobs and one pending job for this tenant.
		var completedIDs []string
		for i := 0; i < 3; i++ {
			j := newITJob(tenantID)
			Expect(store.CreateJob(ctx, j)).To(Succeed(), "CreateJob failed")
			Expect(store.UpdateJobStatus(ctx, j.JobID, pipeline.JobStatusCompleted, nil)).To(Succeed(), "UpdateJobStatus(completed) failed")
			completedIDs = append(completedIDs, j.JobID)
		}
		pending := newITJob(tenantID)
		Expect(store.CreateJob(ctx, pending)).To(Succeed(), "CreateJob(pending) failed")

		// Filter by completed: total 3.
		jobs, total, err := store.ListJobs(ctx, tenantID, pipeline.JobFilter{Status: pipeline.JobStatusCompleted, Limit: 2, Offset: 0})
		Expect(err).NotTo(HaveOccurred(), "ListJobs(page 1) failed")
		Expect(total).To(Equal(int64(3)), "ListJobs total")
		Expect(jobs).To(HaveLen(2), "ListJobs page 1 len (limit)")
		for _, j := range jobs {
			Expect(j.Status).To(Equal(pipeline.JobStatusCompleted), "ListJobs returned status (filtered)")
		}

		// Second page returns the remaining completed job.
		page2, _, err := store.ListJobs(ctx, tenantID, pipeline.JobFilter{Status: pipeline.JobStatusCompleted, Limit: 2, Offset: 2})
		Expect(err).NotTo(HaveOccurred(), "ListJobs(page 2) failed")
		Expect(page2).To(HaveLen(1), "ListJobs page 2 len")

		// The two pages together cover exactly the three completed jobs we created,
		// with no overlap — proving pagination returns the right rows, not just the
		// right counts.
		returned := make(map[string]bool)
		for _, j := range jobs {
			returned[j.JobID] = true
		}
		for _, j := range page2 {
			returned[j.JobID] = true
		}
		Expect(returned).To(HaveLen(3), "ListJobs pages covered distinct jobs (no overlap)")
		for _, id := range completedIDs {
			Expect(returned[id]).To(BeTrue(), "ListJobs pages missing completed job %s", id)
		}

		// No filter: all four jobs for the tenant.
		_, totalAll, err := store.ListJobs(ctx, tenantID, pipeline.JobFilter{})
		Expect(err).NotTo(HaveOccurred(), "ListJobs(no filter) failed")
		Expect(totalAll).To(Equal(int64(4)), "ListJobs total (no filter)")
	})
})

var _ = Describe("PGStore on a deleted tenant", func() {
	// The tenant is soft-deleted with a superuser UPDATE: delete_tenant needs
	// a signed attestation, and enter_tenant reads only the row state.
	It("refuses writes with an actionable error and leaves the jobs table unchanged", func() {
		store, suPool, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())
		DeferCleanup(func() {
			_ = suPool.Exec(context.Background(), "UPDATE tenants SET status = 'active', deleted_at = NULL, deleted_by = NULL WHERE tenant_id = $1", tenantID)
		})
		Expect(suPool.Exec(ctx, "UPDATE tenants SET status = 'deleted', deleted_at = now(), deleted_by = 'test' WHERE tenant_id = $1", tenantID)).To(Succeed())

		jobState := func() (count int, status string) {
			Expect(suPool.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE tenant_id = $1", tenantID).Scan(&count)).To(Succeed())
			Expect(suPool.QueryRow(ctx, "SELECT status FROM jobs WHERE job_id = $1", job.JobID).Scan(&status)).To(Succeed())
			return count, status
		}

		err := store.CreateJob(ctx, newITJob(tenantID))
		Expect(db.IsPgErrorCode(err, "42501")).To(BeTrue(), "want insufficient_privilege, got %v", err)
		Expect(err.Error()).To(ContainSubstring("admin tenant restore"))

		err = store.UpdateJobStatus(ctx, job.JobID, pipeline.JobStatusRunning, nil)
		Expect(db.IsPgErrorCode(err, "42501")).To(BeTrue(), "want insufficient_privilege, got %v", err)
		Expect(err.Error()).To(ContainSubstring("admin tenant restore"))

		count, status := jobState()
		Expect(count).To(Equal(1))
		Expect(status).To(Equal(string(pipeline.JobStatusPending)))
	})
})

// The job's own context is cancelled before the cancellation is recorded;
// PGStore cannot begin a transaction on it, so these specs prove the writes
// are made on a context that outlives the job.
var _ = Describe("Service cancellation against PGStore", func() {
	It("records a cancelled job and its running stage as cancelled, and the job does not resume", func() {
		store, _, tenantID, ctx := setupPGStore()
		jobID := uuid.New().String()
		job := startStuckClassifyJob(ctx, store, tenantID, jobID)
		Eventually(func() pipeline.StageStatus {
			stages, err := store.GetStages(ctx, jobID)
			Expect(err).NotTo(HaveOccurred())
			return stagesByName(stages)["classify"].Status
		}).Should(Equal(pipeline.StageStatusRunning))

		_, err := job.svc.CancelJob(ctx, connect.NewRequest(&pb.CancelJobRequest{JobId: jobID}))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() pipeline.JobStatus {
			got, err := store.GetJob(ctx, jobID)
			Expect(err).NotTo(HaveOccurred())
			return got.Status
		}).Should(Equal(pipeline.JobStatusCancelled))
		Eventually(func() []string { return publishedStates(job.bus, tenantID, jobID) }).Should(ContainElement("cancelled"))

		stages, err := store.GetStages(ctx, jobID)
		Expect(err).NotTo(HaveOccurred())
		byName := stagesByName(stages)
		Expect(byName["classify"].Status).To(Equal(pipeline.StageStatusCancelled))
		Expect(byName["classify"].CompletedAt).NotTo(BeNil(), "a cancelled stage records when it ended")
		Expect(byName["synthesis"].Status).To(Equal(pipeline.StageStatusPending))
		Expect(byName["graph"].Status).To(Equal(pipeline.StageStatusPending))

		resumable, err := store.GetResumableJobs(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(resumable).NotTo(ContainElement(HaveField("JobID", jobID)))
	})

	It("leaves a job interrupted by Stop running and resumable", func() {
		store, _, tenantID, ctx := setupPGStore()
		jobID := uuid.New().String()
		job := startStuckClassifyJob(ctx, store, tenantID, jobID)

		stopCtx, stopCancel := context.WithTimeout(ctx, 30*time.Second)
		defer stopCancel()
		Expect(job.svc.Stop(stopCtx)).To(Succeed())

		got, err := store.GetJob(ctx, jobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Status).To(Equal(pipeline.JobStatusRunning))
		resumable, err := store.GetResumableJobs(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(resumable).To(ContainElement(HaveField("JobID", jobID)))
	})
})

var _ = Describe("PGStore stage progress integration", func() {
	It("accumulates deltas onto a stage's row, takes the latest total and keeps the latest success and wait, as the restricted role", func() {
		store, _, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())

		first := time.Now().UTC().Truncate(time.Microsecond)
		earlier := first.Add(-time.Minute)
		Expect(store.AddStageProgress(ctx, job.JobID, "classify", analysis.ProgressDelta{
			Total: 10, Succeeded: 3, Failed: 1, Retried: 2, CacheHits: 1, LastSuccessAt: &first, LastWaitingAt: &first,
			Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureTimeout, Model: "panel-2"}: 1},
		})).To(Succeed())
		// A resumed stage: a new total, and a success and a wait older
		// than the stored ones.
		Expect(store.AddStageProgress(ctx, job.JobID, "classify", analysis.ProgressDelta{
			Total: 8, Succeeded: 2, Failed: 2, Retried: 1, LastSuccessAt: &earlier, LastWaitingAt: &earlier,
			Failures: map[analysis.FailureKey]int{
				{Reason: analysis.FailureTimeout, Model: "panel-2"}:         1,
				{Reason: analysis.FailureOutputTruncated, Model: "panel-3"}: 1,
			},
		})).To(Succeed())
		Expect(store.AddStageProgress(ctx, job.JobID, "classify", analysis.ProgressDelta{Total: 8, Failed: 1,
			Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureOther}: 1}})).To(Succeed())
		Expect(store.AddStageProgress(ctx, job.JobID, "requires", analysis.ProgressDelta{Total: 4})).To(Succeed())

		got, err := store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(2))
		classify := got["classify"]
		Expect(classify.LastSuccessAt).NotTo(BeNil())
		Expect(*classify.LastSuccessAt).To(BeTemporally("==", first))
		Expect(classify.LastWaitingAt).NotTo(BeNil())
		Expect(*classify.LastWaitingAt).To(BeTemporally("==", first))
		classify.LastSuccessAt = nil
		classify.LastWaitingAt = nil
		Expect(classify).To(Equal(pipeline.StageProgress{
			Total: 8, Done: 9, Succeeded: 5, Failed: 4, Retried: 3, CacheHits: 1,
			Failures: map[analysis.FailureKey]int{
				{Reason: analysis.FailureTimeout, Model: "panel-2"}:         2,
				{Reason: analysis.FailureOutputTruncated, Model: "panel-3"}: 1,
				{Reason: analysis.FailureOther}:                             1,
			},
		}), "the breakdown is added per reason and model, and sums to tasks_failed")
		Expect(got["requires"]).To(Equal(pipeline.StageProgress{Total: 4}))
	})

	It("starts a stage's row over on a Replace delta, so a resumed run shows its own counts and times and a stage that is not run again keeps its own", func() {
		store, _, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())

		earlier := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
		// A failed run: 1829 of 1830 tasks finished, one failed.
		Expect(store.AddStageProgress(ctx, job.JobID, "requires", analysis.ProgressDelta{
			Replace: true, Total: 1830, Succeeded: 1828, Failed: 1, Retried: 2, CacheHits: 5, LastSuccessAt: &earlier, LastWaitingAt: &earlier,
			Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureTimeout, Model: "panel-2"}: 1},
		})).To(Succeed())
		Expect(store.AddStageProgress(ctx, job.JobID, "classify", analysis.ProgressDelta{Replace: true, Total: 3, Succeeded: 3})).To(Succeed())

		// The resumed run answers every task from the result cache.
		Expect(store.AddStageProgress(ctx, job.JobID, "requires", analysis.ProgressDelta{
			Replace: true, Total: 1830, Succeeded: 1830, CacheHits: 1830,
		})).To(Succeed())
		// A late delta of the resumed run adds to its row, not to the old one.
		Expect(store.AddStageProgress(ctx, job.JobID, "requires", analysis.ProgressDelta{Total: 1830, Retried: 1})).To(Succeed())

		got, err := store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got["requires"]).To(Equal(pipeline.StageProgress{
			Total: 1830, Done: 1830, Succeeded: 1830, Retried: 1, CacheHits: 1830,
		}), "done never exceeds total, last success and last wait are the new run's (none), and so is the failure breakdown (none)")
		Expect(got["classify"]).To(Equal(pipeline.StageProgress{Total: 3, Done: 3, Succeeded: 3}))
	})

	It("clears the progress of the stages ResetStagesFrom resets and keeps the earlier ones'", func() {
		store, _, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())
		stages := []string{"classify", "requires", "relationship"}
		Expect(store.CreateStages(ctx, job.JobID, stages)).To(Succeed())
		for _, stage := range stages {
			Expect(store.AddStageProgress(ctx, job.JobID, stage, analysis.ProgressDelta{Total: 2, Succeeded: 2})).To(Succeed())
		}

		Expect(store.ResetStagesFrom(ctx, job.JobID, "requires", stages)).To(Succeed())

		got, err := store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(1))
		Expect(got["classify"]).To(Equal(pipeline.StageProgress{Total: 2, Done: 2, Succeeded: 2}))
	})

	It("shows another tenant nothing and refuses its writes to the job, leaving the rows unchanged", func() {
		store, suPool, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())
		Expect(store.AddStageProgress(ctx, job.JobID, "classify", analysis.ProgressDelta{Total: 2, Succeeded: 1, Failed: 1,
			Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureTimeout, Model: "panel-2"}: 1}})).To(Succeed())

		otherTenant := fmt.Sprintf("pipeline-it-%s", uuid.New().String())
		Expect(db.EnsureTenant(ctx, suPool, otherTenant, "pipeline-it-other")).To(Succeed())
		otherCtx, err := tenant.WithTenant(context.Background(), otherTenant)
		Expect(err).NotTo(HaveOccurred())

		got, err := store.GetStageProgress(otherCtx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())

		err = store.AddStageProgress(otherCtx, job.JobID, "classify", analysis.ProgressDelta{Total: 99, Failed: 5,
			Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureOther, Model: "tenant-b"}: 5}})
		Expect(err).To(MatchError(pipeline.ErrNotFound))

		var rows, failed int
		Expect(suPool.QueryRow(ctx,
			`SELECT count(*), COALESCE(sum(tasks_failed), 0) FROM job_stage_progress WHERE job_id = $1`, job.JobID).
			Scan(&rows, &failed)).To(Succeed())
		Expect(rows).To(Equal(1), "no row was written under the other tenant")
		Expect(failed).To(Equal(1))
		own, err := store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(own["classify"]).To(Equal(pipeline.StageProgress{Total: 2, Done: 2, Succeeded: 1, Failed: 1,
			Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureTimeout, Model: "panel-2"}: 1}}),
			"the other tenant neither read nor changed the breakdown")
	})

	It("refuses a non-array breakdown by the table's check, and reads a malformed one as unavailable with the counts kept, as the restricted role", func() {
		store, suPool, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())
		Expect(store.AddStageProgress(ctx, job.JobID, "requires", analysis.ProgressDelta{Total: 2, Failed: 1,
			Failures: map[analysis.FailureKey]int{{Reason: analysis.FailureTimeout, Model: "panel-2"}: 1}})).To(Succeed())

		err := suPool.Exec(ctx, `UPDATE job_stage_progress SET failures = '{"timeout":{"panel-2":1}}' WHERE job_id = $1`, job.JobID)
		Expect(err).To(MatchError(ContainSubstring("job_stage_progress_failures_check")))
		got, err := store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got["requires"].Failures).To(Equal(map[analysis.FailureKey]int{{Reason: analysis.FailureTimeout, Model: "panel-2"}: 1}),
			"the refused update changed nothing")

		Expect(suPool.Exec(ctx, `UPDATE job_stage_progress SET failures = '[{"reason":"bogus","model":"","count":1}]' WHERE job_id = $1`,
			job.JobID)).To(Succeed())
		got, err = store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred(), "a bad breakdown does not take the job's progress down")
		Expect(got["requires"]).To(Equal(pipeline.StageProgress{Total: 2, Done: 1, Failed: 1, FailuresUnavailable: true}))

		otherTenant := fmt.Sprintf("pipeline-it-%s", uuid.New().String())
		Expect(db.EnsureTenant(ctx, suPool, otherTenant, "pipeline-it-other")).To(Succeed())
		otherCtx, err := tenant.WithTenant(context.Background(), otherTenant)
		Expect(err).NotTo(HaveOccurred())
		others, err := store.GetStageProgress(otherCtx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(others).To(BeEmpty(), "another tenant still sees nothing")
	})

	It("merges two concurrent writes' breakdowns of one stage without losing either, as the restricted role", func() {
		store, _, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())

		deltas := []analysis.ProgressDelta{
			{Total: 6, Failed: 3, Failures: map[analysis.FailureKey]int{
				{Reason: analysis.FailureTimeout, Model: "panel-2"}: 2, {Reason: analysis.FailureLLMError, Model: "panel-3"}: 1}},
			{Total: 6, Failed: 2, Failures: map[analysis.FailureKey]int{
				{Reason: analysis.FailureTimeout, Model: "panel-2"}: 1, {Reason: analysis.FailureOther}: 1}},
		}
		start := make(chan struct{})
		errs := make([]error, len(deltas))
		var wg sync.WaitGroup
		for i, d := range deltas {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				<-start
				errs[i] = store.AddStageProgress(ctx, job.JobID, "requires", d)
			}()
		}
		close(start)
		wg.Wait()
		Expect(errs).To(HaveEach(Succeed()))

		got, err := store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got["requires"]).To(Equal(pipeline.StageProgress{Total: 6, Done: 5, Failed: 5, Failures: map[analysis.FailureKey]int{
			{Reason: analysis.FailureTimeout, Model: "panel-2"}:  3,
			{Reason: analysis.FailureLLMError, Model: "panel-3"}: 1,
			{Reason: analysis.FailureOther}:                      1,
		}}))
	})

	It("stores the breakdown ordered by count, then reason and model in byte order", func() {
		store, suPool, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())
		Expect(store.AddStageProgress(ctx, job.JobID, "requires", analysis.ProgressDelta{Total: 9, Failed: 4,
			Failures: map[analysis.FailureKey]int{
				{Reason: analysis.FailureTimeout, Model: "b"}: 1, {Reason: analysis.FailureTimeout, Model: "B"}: 1,
				{Reason: analysis.FailureTimeout, Model: "a"}: 2}})).To(Succeed())

		var stored string
		Expect(suPool.QueryRow(ctx, `SELECT failures::text FROM job_stage_progress WHERE job_id = $1`, job.JobID).Scan(&stored)).To(Succeed())
		Expect(stored).To(Equal(`[{"count": 2, "model": "a", "reason": "timeout"}, {"count": 1, "model": "B", "reason": "timeout"}, ` +
			`{"count": 1, "model": "b", "reason": "timeout"}]`))
	})

	It("fails closed without a tenant", func() {
		store, _, tenantID, ctx := setupPGStore()
		job := newITJob(tenantID)
		Expect(store.CreateJob(ctx, job)).To(Succeed())

		Expect(store.AddStageProgress(context.Background(), job.JobID, "classify", analysis.ProgressDelta{Total: 1})).
			To(MatchError(tenant.ErrNoTenant))
		_, err := store.GetStageProgress(context.Background(), job.JobID)
		Expect(err).To(MatchError(tenant.ErrNoTenant))
		got, err := store.GetStageProgress(ctx, job.JobID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})
})
