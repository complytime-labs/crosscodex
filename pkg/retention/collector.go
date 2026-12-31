package retention

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/jobconfig"
	"github.com/complytime-labs/crosscodex/pkg/storage"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// Collector produces Candidates from a backing store for retention evaluation.
type Collector interface {
	Collect(ctx context.Context, p Policy, now time.Time) ([]Candidate, error)
}

// dbCollector collects completed jobs from Postgres.
type dbCollector struct {
	conn db.Connection
}

// NewDBCollector returns a Collector that scans completed jobs from the given
// Postgres connection. Only jobs whose retention has expired are returned.
func NewDBCollector(conn db.Connection) Collector {
	return &dbCollector{conn: conn}
}

// Collect queries all completed jobs and returns those whose retention has expired.
func (c *dbCollector) Collect(ctx context.Context, p Policy, now time.Time) ([]Candidate, error) {
	// conn is a TenantConnection (its Query is rejected outside a transaction),
	// so the scan MUST run inside Begin. The request tenant carried in ctx scopes
	// the jobs read via RLS.
	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("db collector: begin: %w", err)
	}
	// Rollback after a successful Commit is a harmless no-op (pgx returns
	// ErrTxClosed, which we discard); the guard also covers the error paths.
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(ctx, `SELECT job_id, tenant_id, created_at FROM jobs WHERE status='completed'`)
	if err != nil {
		return nil, fmt.Errorf("db collector: query: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var candidates []Candidate
	for rows.Next() {
		var jobID, tenantID string
		var createdAt time.Time
		if err := rows.Scan(&jobID, &tenantID, &createdAt); err != nil {
			return nil, err
		}
		if !p.Expired(ClassJobResults, tenantID, createdAt, now) {
			continue
		}
		candidates = append(candidates, Candidate{
			Store:     StorePostgres,
			Class:     ClassJobResults,
			ID:        jobID,
			TenantID:  tenantID,
			CreatedAt: createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() //nolint:errcheck  // release before Commit
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("db collector: commit: %w", err)
	}
	return candidates, nil
}

// catalogCollector collects catalogs from Postgres. Every catalog is a
// candidate (there is no status filter as with jobs); expiry is decided per row
// by the policy against created_at. A catalog that is its document's current
// version (catalog_documents.current_catalog_id) is returned Protected: the
// lineage foreign key forbids deleting it, so the engine skips it instead of
// archiving it and failing the purge on every scan.
type catalogCollector struct {
	conn db.Connection
}

// NewCatalogCollector returns a Collector that scans catalogs from the given
// Postgres connection. Only catalogs whose retention has expired are returned;
// their classifications, controls, and embeddings are purged as dependents.
// The connection's role must be able to SELECT catalog_documents and jobs
// (app_user can; see migration 001_initial_schema).
func NewCatalogCollector(conn db.Connection) Collector {
	return &catalogCollector{conn: conn}
}

// Collect queries all catalogs and returns those whose retention has expired,
// each with the jobs that used it (Candidate.JobIDs).
func (c *catalogCollector) Collect(ctx context.Context, p Policy, now time.Time) ([]Candidate, error) {
	// conn is a TenantConnection (its Query is rejected outside a transaction),
	// so the scan MUST run inside Begin. The request tenant carried in ctx scopes
	// the catalogs read via RLS. The jobs policy would hide other users' jobs
	// from a ctx that carries a user, and with them the holds on those jobs.
	ctx = tenant.WithoutUser(ctx)
	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("catalog collector: begin: %w", err)
	}
	// Rollback after a successful Commit is a harmless no-op (pgx returns
	// ErrTxClosed, which we discard); the guard also covers the error paths.
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(ctx, `
		SELECT c.catalog_id, c.tenant_id, c.created_at, d.current_catalog_id IS NOT NULL
		FROM catalogs c
		LEFT JOIN catalog_documents d
		  ON d.tenant_id = c.tenant_id AND d.current_catalog_id = c.catalog_id`)
	if err != nil {
		return nil, fmt.Errorf("catalog collector: query: %w", err)
	}
	defer rows.Close() //nolint:errcheck

	var candidates []Candidate
	for rows.Next() {
		var catalogID, tenantID string
		var createdAt time.Time
		var current bool
		if err := rows.Scan(&catalogID, &tenantID, &createdAt, &current); err != nil {
			return nil, err
		}
		if !p.Expired(ClassCatalogs, tenantID, createdAt, now) {
			continue
		}
		candidates = append(candidates, Candidate{
			Store:     StorePostgres,
			Class:     ClassCatalogs,
			ID:        catalogID,
			TenantID:  tenantID,
			CreatedAt: createdAt,
			Protected: current,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() //nolint:errcheck  // release before the next query
	if len(candidates) > 0 {
		if err := addCatalogJobs(ctx, tx, candidates); err != nil {
			return nil, fmt.Errorf("catalog collector: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("catalog collector: commit: %w", err)
	}
	return candidates, nil
}

// addCatalogJobs sets JobIDs on each of catalogs, in job ID order. Which
// catalogs a job used is decided by jobconfig.ExtractCatalogs, not by a SQL
// filter, so it reads every job of the tenant. A job whose stored config
// cannot be read is added to every catalog: it may have used any of them.
func addCatalogJobs(ctx context.Context, tx db.Transaction, catalogs []Candidate) error {
	rows, err := tx.Query(ctx, `SELECT job_id, config FROM jobs ORDER BY job_id`)
	if err != nil {
		return fmt.Errorf("query job configs: %w", err)
	}
	defer rows.Close() //nolint:errcheck
	for rows.Next() {
		var jobID string
		var stored []byte
		if err := rows.Scan(&jobID, &stored); err != nil {
			return fmt.Errorf("scan job config: %w", err)
		}
		used, ok := jobconfig.ExtractCatalogs(stored)
		for i := range catalogs {
			if !ok || slices.Contains(used.CatalogIDs(), catalogs[i].ID) {
				catalogs[i].JobIDs = append(catalogs[i].JobIDs, jobID)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read job configs: %w", err)
	}
	return nil
}

// objectCollector collects objects of a given DataClass from an object store.
type objectCollector struct {
	prov     storage.Provider
	class    DataClass
	tenantID string
}

// NewObjectCollector returns a Collector that scans objects of the given class
// from the provider. The provider must already be scoped to the tenant's store;
// tenantID is used only for policy lookup and Candidate stamping.
func NewObjectCollector(prov storage.Provider, class DataClass, tenantID string) Collector {
	return &objectCollector{prov: prov, class: class, tenantID: tenantID}
}

// classPrefix returns the object key prefix for the given DataClass.
func classPrefix(class DataClass) string {
	switch class {
	case ClassAttestation:
		return "attestation/"
	default:
		return string(class) + "/"
	}
}

// attestationJob returns the job that stored the attestation at key,
// attestation/<job ID>/<name>. ok is false for a key that names no job: a
// catalog import's signed record is at attestation/ingest/<document ID>.
func attestationJob(key string) (jobID string, ok bool) {
	jobID, _, ok = strings.Cut(strings.TrimPrefix(key, classPrefix(ClassAttestation)), "/")
	return jobID, ok && jobID != "" && jobID != "ingest"
}

// Collect lists all objects for the collector's class and returns those whose
// retention has expired. Size and LastModified come from List metadata directly —
// no per-object Stat call is made.
func (c *objectCollector) Collect(ctx context.Context, p Policy, now time.Time) ([]Candidate, error) {
	prefix := classPrefix(c.class)
	objects, err := c.prov.List(ctx, prefix)
	if err != nil {
		return nil, err
	}

	var candidates []Candidate
	for _, meta := range objects {
		createdAt := time.Unix(meta.LastModified, 0).UTC()
		if !p.Expired(c.class, c.tenantID, createdAt, now) {
			continue
		}
		cand := Candidate{
			Store:     StoreObject,
			Class:     c.class,
			ID:        meta.Key,
			TenantID:  c.tenantID,
			CreatedAt: createdAt,
			Size:      meta.Size,
			ObjectKey: meta.Key,
		}
		if jobID, ok := attestationJob(meta.Key); c.class == ClassAttestation && ok {
			cand.JobIDs = []string{jobID}
		} else {
			cand.UnknownJob = true
		}
		candidates = append(candidates, cand)
	}
	return candidates, nil
}
