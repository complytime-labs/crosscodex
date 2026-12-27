package pipeline

import (
	"context"
	"time"

	"github.com/complytime-labs/crosscodex/internal/analysis"
	"github.com/complytime-labs/crosscodex/internal/synthesis"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

type JobStatus string

const (
	JobStatusPending   JobStatus = "pending"
	JobStatusRunning   JobStatus = "running"
	JobStatusCompleted JobStatus = "completed"
	JobStatusFailed    JobStatus = "failed"
	JobStatusCancelled JobStatus = "cancelled"
)

type StageStatus string

const (
	StageStatusPending   StageStatus = "pending"
	StageStatusRunning   StageStatus = "running"
	StageStatusCompleted StageStatus = "completed"
	StageStatusFailed    StageStatus = "failed"
	// StageStatusCancelled marks a stage that was running when its job was
	// cancelled: it neither completed nor failed on its own.
	StageStatusCancelled StageStatus = "cancelled"
)

type Job struct {
	JobID        string
	TenantID     string
	Status       JobStatus
	Config       []byte
	CreatedBy    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	ErrorMessage string
	// ErrorClass classifies ErrorMessage's cause; see ClassifyJobError.
	ErrorClass JobErrorClass
}

// JobCreator returns the created_by of a job created in ctx: the calling
// user, else tenantID for a system call that carries no user. The jobs RLS
// policy refuses a row whose created_by differs from a set app.current_user
// (pkg/db leaves it unset for an admin of the tenant), and the gateway lists
// a non-admin only the jobs it created.
func JobCreator(ctx context.Context, tenantID string) string {
	if user := tenant.UserFromContext(ctx); user != "" {
		return user
	}
	return tenantID
}

type Stage struct {
	JobID        string
	StageName    string
	Status       StageStatus
	StartedAt    *time.Time
	CompletedAt  *time.Time
	RetryCount   int
	ErrorMessage string
	TenantID     string
	// CacheAttempt is the result-cache attempt whose checkpoint sealed this
	// analyzer stage's completion (analysis.MetadataCacheAttempt), or "".
	// Untrusted: a reader verifies the checkpoint it names, and a database
	// writer could repoint it to another signed attempt of the same job and
	// analyzer.
	CacheAttempt string
	// PanelRecord is the JSON the panel diversity check stored for a panel
	// analyzer stage (see panelRecord), or "" before it ran or for a stage
	// that predates it.
	PanelRecord string
	// StageRecord is the JSON (cleaning.StageRecord) naming the prompt and
	// model revisions that produced the stage's result, or "" for a stage
	// that rendered no prompt, has not completed, or predates the record.
	StageRecord string
}

type JobFilter struct {
	Status JobStatus
	Limit  int
	Offset int
}

type SynthesisExecutor interface {
	Execute(ctx context.Context, jobID string, inputs []synthesis.SynthesisInput,
		classifications map[string]synthesis.Classification) (*synthesis.ExecuteResult, error)
}

// StageProgress is one analyzer stage's stored task progress
// (job_stage_progress). Done is Succeeded+Failed; Succeeded includes
// CacheHits; Retried counts retry attempts, not tasks. Counts accumulate
// across a resumed stage's runs, and Total is the latest run's task count.
// LastSuccessAt is the latest worker success, nil before the first one;
// cache hits never set it. LastWaitingAt is when the stage was last seen
// waiting while the workers ran other work (analysis.ProgressDelta), nil when
// it has not been. Failures breaks Failed down by reason and model; its
// counts sum to Failed, and it is nil when there are none.
// FailuresUnavailable is set when the stored breakdown could not be read;
// Failures is then nil, which does not mean no task failed, and Failed is
// still the stored count.
type StageProgress struct {
	Total, Done, Succeeded, Failed, Retried, CacheHits int
	LastSuccessAt                                      *time.Time
	LastWaitingAt                                      *time.Time
	Failures                                           map[analysis.FailureKey]int
	FailuresUnavailable                                bool
}
