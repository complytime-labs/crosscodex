package retention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var (
	// ErrHoldNameInUse is returned by HoldStore.Create when an unreleased hold
	// of the same tenant already has the name. Names are unique per tenant
	// among unreleased holds, so another tenant's hold never causes it.
	ErrHoldNameInUse = errors.New("an unreleased hold with this name already exists")
	// ErrHoldNotFound is returned by HoldStore.Release when the caller's tenant
	// has no unreleased hold with the name. A hold that never existed, one
	// already released, another tenant's hold and a global hold (which no
	// tenant releases) are indistinguishable.
	ErrHoldNotFound = errors.New("no unreleased hold with this name")
)

// HoldScope defines the matching criteria for a legal or compliance hold.
// Empty fields act as wildcards that match any candidate value.
type HoldScope struct {
	// CreatedBefore restricts the hold to candidates created before this time.
	// Nil matches candidates of any age.
	CreatedBefore *time.Time
	// TenantID restricts the hold to candidates belonging to this tenant.
	// An empty string matches candidates from any tenant.
	TenantID string
	// JobID restricts the hold to this job: its results, its attestations and
	// the catalogs it used (see Hold.Covers). An empty string matches
	// candidates of any job and of none.
	JobID string
}

// Hold represents a legal or compliance hold that prevents retention purge
// of matching data candidates. A hold is active while ReleasedAt is nil.
type Hold struct {
	ID         string
	Name       string
	Scope      HoldScope
	CreatedAt  time.Time
	CreatedBy  string
	ExpiresAt  *time.Time
	ReleasedAt *time.Time
	ReleasedBy string
}

// ActiveAt reports whether the hold is active at the given time.
// A hold is active when it has not been released and has not expired.
func (h Hold) ActiveAt(now time.Time) bool {
	if h.ReleasedAt != nil {
		return false
	}
	return h.ExpiresAt == nil || h.ExpiresAt.After(now)
}

// Covers reports whether this hold applies to the given candidate.
// Every non-empty/non-nil scope field must match; unset fields are wildcards.
// Matching semantics:
//   - CreatedBefore set: candidate matches only if c.CreatedAt.Before(*CreatedBefore)
//   - TenantID set: must equal c.TenantID
//   - JobID set: must equal c.ID (a job-results candidate's ID is its job id)
//     or be one of c.JobIDs, unless c.UnknownJob
func (h Hold) Covers(c Candidate) bool {
	s := h.Scope
	if s.CreatedBefore != nil && !c.CreatedAt.Before(*s.CreatedBefore) {
		return false
	}
	if s.TenantID != "" && c.TenantID != s.TenantID {
		return false
	}
	if s.JobID != "" && c.ID != s.JobID && !c.UnknownJob && !slices.Contains(c.JobIDs, s.JobID) {
		return false
	}
	return true
}

// HoldStore persists and retrieves retention holds.
type HoldStore interface {
	// Create wraps ErrHoldNameInUse when an unreleased hold of the ctx tenant
	// has the name.
	Create(ctx context.Context, h Hold) (Hold, error)
	// Release releases the ctx tenant's unreleased hold with the name, never
	// another tenant's or a global one, and wraps ErrHoldNotFound when there
	// is none.
	Release(ctx context.Context, name, releasedBy string) error
	List(ctx context.Context) ([]Hold, error)
	Active(ctx context.Context, now time.Time) ([]Hold, error)
}

// HoldChecker evaluates whether any hold covers a given candidate.
type HoldChecker struct {
	holds []Hold
}

// NewHoldChecker returns a HoldChecker preloaded with the given holds.
func NewHoldChecker(active []Hold) HoldChecker {
	return HoldChecker{holds: active}
}

// Held reports whether any hold in the checker covers the candidate.
func (hc HoldChecker) Held(c Candidate) bool {
	for _, h := range hc.holds {
		if h.Covers(c) {
			return true
		}
	}
	return false
}

// pgHoldStore is a Postgres-backed HoldStore.
type pgHoldStore struct {
	conn db.Connection
}

// NewPgHoldStore returns a HoldStore backed by the given db.Connection.
func NewPgHoldStore(conn db.Connection) HoldStore {
	return &pgHoldStore{conn: conn}
}

// holdCols is the ordered column list used in SELECT and RETURNING clauses.
const holdCols = `id, name, tenant_id, created_before, job_id,
    created_at, created_by, expires_at, released_at, released_by`

// scanHold reads a single Hold from any value that supports Scan.
// Accepts db.Row (from QueryRow) and db.Rows (from Query) since both expose Scan.
func scanHold(s interface{ Scan(...any) error }) (Hold, error) {
	var h Hold
	var tenantID *string
	var createdBefore *time.Time
	var jobID *string
	var expiresAt *time.Time
	var releasedAt *time.Time
	var releasedBy *string

	err := s.Scan(
		&h.ID,
		&h.Name,
		&tenantID,
		&createdBefore,
		&jobID,
		&h.CreatedAt,
		&h.CreatedBy,
		&expiresAt,
		&releasedAt,
		&releasedBy,
	)
	if err != nil {
		return Hold{}, err
	}
	if tenantID != nil {
		h.Scope.TenantID = *tenantID
	}
	h.Scope.CreatedBefore = createdBefore
	if jobID != nil {
		h.Scope.JobID = *jobID
	}
	h.ExpiresAt = expiresAt
	h.ReleasedAt = releasedAt
	if releasedBy != nil {
		h.ReleasedBy = *releasedBy
	}
	return h, nil
}

// scanHolds drains a Rows result into a slice of Hold values.
func scanHolds(rows db.Rows) ([]Hold, error) {
	defer rows.Close() //nolint:errcheck
	var holds []Hold
	for rows.Next() {
		h, err := scanHold(rows)
		if err != nil {
			return nil, err
		}
		holds = append(holds, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return holds, nil
}

// Create inserts a new hold and returns it with the database-assigned ID.
// The insert runs inside a tenant-scoped transaction so RLS applies.
func (s *pgHoldStore) Create(ctx context.Context, h Hold) (Hold, error) {
	var tenantID *string
	if h.Scope.TenantID != "" {
		tenantID = &h.Scope.TenantID
	}
	var jobID *string
	if h.Scope.JobID != "" {
		jobID = &h.Scope.JobID
	}

	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return Hold{}, fmt.Errorf("hold store: begin create: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(ctx, `
		INSERT INTO public.retention_holds
			(name, tenant_id, created_before, job_id, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+holdCols,
		h.Name,
		tenantID,
		h.Scope.CreatedBefore,
		jobID,
		h.CreatedBy,
		h.ExpiresAt,
	)
	created, err := scanHold(row)
	if err != nil {
		// SQLSTATE 23505 is the partial unique index on a tenant's unreleased
		// names (retention_holds_tenant_name_active_uidx).
		if db.IsPgErrorCode(err, "23505") {
			return Hold{}, fmt.Errorf("hold store: create: %w", ErrHoldNameInUse)
		}
		return Hold{}, fmt.Errorf("hold store: create: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Hold{}, fmt.Errorf("hold store: commit create: %w", err)
	}
	return created, nil
}

// Release marks the ctx tenant's named active hold as released. A name with
// no such hold (unknown, already released, another tenant's, which RLS hides,
// or only a global hold's, which the tenant filter skips) updates no row and
// returns ErrHoldNotFound. The update runs inside a tenant-scoped transaction
// so RLS applies; the explicit tenant filter keeps a global hold of the same
// name out of the update, whose WITH CHECK would otherwise fail it.
func (s *pgHoldStore) Release(ctx context.Context, name, releasedBy string) error {
	tenantID, err := tenant.FromContext(ctx)
	if err != nil {
		return fmt.Errorf("hold store: begin release: %w", db.ErrTenantRequired)
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("hold store: begin release: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var releasedID string
	err = tx.QueryRow(ctx, `
		UPDATE public.retention_holds
		SET released_at = now(), released_by = $2
		WHERE tenant_id = $3 AND name = $1 AND released_at IS NULL
		RETURNING id`,
		name, releasedBy, tenantID,
	).Scan(&releasedID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("hold store: release: %w", ErrHoldNotFound)
	}
	if err != nil {
		return fmt.Errorf("hold store: release: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("hold store: commit release: %w", err)
	}
	return nil
}

// List returns all holds (active and released) ordered by creation time descending.
// The query runs inside a tenant-scoped transaction so RLS applies.
func (s *pgHoldStore) List(ctx context.Context) ([]Hold, error) {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("hold store: begin list: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(ctx, `
		SELECT `+holdCols+`
		FROM public.retention_holds
		ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("hold store: list: %w", err)
	}
	holds, err := scanHolds(rows)
	if err != nil {
		return nil, fmt.Errorf("hold store: scan list: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("hold store: commit list: %w", err)
	}
	return holds, nil
}

// Active returns holds that are neither released nor expired as of now.
// The query runs inside a tenant-scoped transaction so RLS applies.
func (s *pgHoldStore) Active(ctx context.Context, now time.Time) ([]Hold, error) {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("hold store: begin active: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(ctx, `
		SELECT `+holdCols+`
		FROM public.retention_holds
		WHERE released_at IS NULL
		  AND (expires_at IS NULL OR expires_at > $1)
		ORDER BY created_at DESC`,
		now,
	)
	if err != nil {
		return nil, fmt.Errorf("hold store: active: %w", err)
	}
	holds, err := scanHolds(rows)
	if err != nil {
		return nil, fmt.Errorf("hold store: scan active: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("hold store: commit active: %w", err)
	}
	return holds, nil
}
