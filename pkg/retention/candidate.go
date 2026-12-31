// Package retention implements data lifecycle policy resolution, candidate
// collection, and expiry evaluation for the crosscodex retention engine.
package retention

import "time"

// DataClass identifies the category of data subject to retention policy.
type DataClass string

const (
	ClassJobResults  DataClass = "job_results"
	ClassCatalogs    DataClass = "catalogs"
	ClassEmbeddings  DataClass = "embeddings"
	ClassAttestation DataClass = "attestation"
)

// Store identifies the storage backend that holds a candidate.
type Store string

const (
	StorePostgres Store = "postgres"
	StoreObject   Store = "object"
)

// Candidate is a single data item eligible for retention evaluation.
type Candidate struct {
	Store     Store
	Class     DataClass
	ID        string
	TenantID  string
	CreatedAt time.Time
	Size      int64
	ObjectKey string
	// Protected marks an expired candidate its store keeps regardless of
	// policy: a catalog that is its document's current version (see
	// catalogCollector). Engine.Scan skips it exactly like a held candidate
	// (counted in Held; not archived, purged or audited).
	Protected bool
	// JobIDs are the jobs the candidate belongs to besides ID itself: the job
	// an attestation is stored under, or the jobs that used a catalog. A hold
	// on any of them covers it.
	JobIDs []string
	// UnknownJob marks a candidate whose job its store cannot tell, such as
	// the signed record of a catalog import, which is filed by document. A
	// hold on any job of the tenant covers it (fail closed).
	UnknownJob bool
}
