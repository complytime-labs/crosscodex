package graphdb

import (
	"context"
	"time"
)

// GraphDB executes openCypher graph queries.
//
// Implementations scope all queries to a tenant-specific graph
// identified by the tenant parameter passed to each method.
//
// Contract (every driver honors it; internal/testspecs.GraphDBContractBehavior
// enforces it, except the clauses its doc comment lists as tested per driver:
// ExecuteQuery execution, concurrent first-time CreateGraph and the
// "ambiguous node ID" error for graphs written before #148):
//
//   - Field, identifier (CheckLabel, CheckIdentifier) and reserved-key validation run
//     before the tenant check. The tenant check is
//     CheckTenant: an empty tenant returns ErrTenantRequired, and a tenant
//     that fails tenant.ValidateTenantID (at most 52 characters, so the
//     graph name crosscodex_<tenant> fits PostgreSQL's 63-byte limit) returns
//     an error wrapping ErrTenantRequired that states the rule. Either way
//     nothing is read or stored.
//   - Labels, written or used as query filters, must pass CheckLabel (an
//     identifier of at most MaxLabelBytes bytes that does not start with
//     "_ag_"); property keys must pass CheckIdentifier. Anything else returns
//     an error wrapping ErrInvalidCypher and stores nothing.
//   - Written Properties (CreateNode, UpsertNode, CreateEdge, BulkCreateEdges) must not
//     use a key the driver writes itself from a Node or Edge field (id,
//     valid_from, valid_to, ...; the sets are ReservedNodeKeys and
//     ReservedEdgeKeys). Such a key returns a *ReservedPropertyError, which
//     wraps ErrInvalidCypher, and stores nothing. Query property filters may
//     use reserved keys.
//   - Operations against a tenant whose graph does not exist return an error
//     wrapping ErrGraphNotFound. CreateGraph is idempotent, including for
//     concurrent first-time calls for one tenant: every call returns nil.
//   - Node IDs are unique across labels within a tenant's graph. CreateNode
//     or UpsertNode given an ID that a node under another label already has
//     returns a *NodeIDConflictError, which wraps ErrNodeIDConflict (never
//     ErrNodeExists, which graph writers treat as success), and changes
//     nothing.
//   - A label names either nodes or edges in a tenant's graph, never both. A
//     write (CreateNode, UpsertNode, CreateEdge, CreateRequiresEdge's
//     REQUIRES, BulkCreateEdges) whose label already names the other kind
//     returns a *LabelKindConflictError, which wraps ErrLabelKindConflict
//     (never ErrNodeExists or ErrEdgeExists), and stores nothing. A label's
//     kind is fixed by the first write that passes validation and the tenant
//     and graph checks, even if that write is then refused (a missing
//     endpoint, ErrNodeIDConflict, ErrEdgeExists, a later label of the same
//     BulkCreateEdges batch conflicting), because agedriver commits the label
//     before the write that needs it.
//   - CreateNode rejects a node whose (label, ID) pair already exists with an
//     error wrapping ErrNodeExists and keeps the stored node unchanged.
//   - UpsertNode validates exactly like CreateNode. With no node under the ID
//     it creates one exactly as CreateNode would and returns created=true.
//     With a node under the same label it replaces the stored node in place
//     and returns created=false: id and valid_from stay as stored
//     (node.ValidFrom applies only on create, because a validity start is
//     historical and moving it would hide the node from earlier AsOf reads),
//     created_by and creation_method are rewritten from the Node fields (an
//     empty string removes the key), and the caller-owned properties become
//     exactly node.Properties, so a stored key absent from node.Properties is
//     removed. valid_to and superseded_by belong to SupersedeFact: with
//     node.ValidTo nil both are kept as stored; with node.ValidTo set,
//     valid_to is overwritten and superseded_by is removed. Edges attached to
//     the node are untouched.
//   - CreateNode and UpsertNode are atomic per ID, including against each
//     other and across labels: concurrent calls for a new ID create exactly
//     one node. One call creates it (CreateNode returns nil or UpsertNode
//     returns created=true); the others behave as if it already existed, so
//     same-label CreateNode calls return ErrNodeExists, same-label UpsertNode
//     calls update it, and calls under another label return
//     ErrNodeIDConflict. agedriver takes a transaction-scoped PostgreSQL
//     advisory lock on (graph, ID) before its MATCH; memdriver holds its
//     mutex.
//   - Edge creation (CreateEdge, CreateRequiresEdge, BulkCreateEdges) requires
//     both endpoints to exist: no match returns an error wrapping
//     ErrNodeNotFound. An ID matching more than one node returns an
//     "ambiguous node ID" error; only a graph written before #148 can hold
//     one, because writers then allowed an ID under several labels.
//   - Creating an edge whose non-empty ID already exists returns an error
//     wrapping ErrEdgeExists. Empty IDs are not deduplicated.
//   - CreateRequiresEdge writes id = RequiresEdge.EdgeID() and
//     valid_from = AnalyzedAt, so it is deduplicated and visible to QueryAsOf.
//     A non-nil Critique adds critique_upheld, critique_rejected and, when
//     non-empty, critique_note (its Note) and critique_outcome (its
//     Outcome); a nil one adds none of them.
//   - BulkCreateEdges is all-or-nothing: on any error nothing is persisted and
//     the returned ID slice is nil. Empty input with a valid tenant returns
//     nil, nil; a malformed tenant is rejected even when the input is empty.
//   - Temporal properties are stored with FormatTime.
//   - QueryRelationships returns edges without valid_to and does not check
//     node validity. QueryAsOf filters edges only: valid_from <= t and
//     (valid_to unset or t < valid_to).
//   - RelationshipQuery.Properties filters the edge's stored properties;
//     SourceProperties and TargetProperties filter the endpoint nodes' stored
//     properties by equality. A node lacking a key never matches it. Empty
//     maps apply no filter. Both query methods apply all three.
//   - Traverse returns every path of length 1..MaxDepth (0 = unlimited) that
//     does not reuse an edge. Direction "inbound" and "both" are honored; any
//     other value means outbound. A missing start node yields no paths and no
//     error. AsOf filters paths with Path.ValidAt; without AsOf, paths
//     through superseded edges are returned too.
//   - SupersedeFact overwrites valid_to unconditionally and records
//     superseded_by when SupersededByJobID is set. A request that sets both
//     NodeID and EdgeID is rejected and changes nothing.
//   - Read-back Properties include the reserved keys (id, valid_from, ...).
//     Property values of type string, bool, float64/float32 and int/int64
//     round-trip (numbers as float64); any other value type, including
//     slices, is stored as its fmt %v string (so []string{"a","b"} reads
//     back as "[a b]"). The only list a driver returns is RequiresEdge
//     models, as []any.
//   - ExecuteQuery replaces whole $name tokens; a token with no matching
//     parameter is left unchanged. A driver without an openCypher engine
//     returns an error wrapping ErrNotSupported.
type GraphDB interface {
	CreateGraph(ctx context.Context, tenant string) error

	// CreateNode stores a node in the tenant's graph. A node whose label and
	// ID both match a stored node returns an error wrapping ErrNodeExists and
	// leaves the stored node unchanged; internal/graph's subscriber writers and
	// the artifacts materializer's ArtifactType nodes treat that as success,
	// while the artifacts materializer accepts an existing Artifact node only
	// when its stored content matches and otherwise returns an error wrapping
	// ErrNodeExists. An ID stored under another label
	// returns a *NodeIDConflictError (ErrNodeIDConflict), which no caller
	// treats as success.
	CreateNode(ctx context.Context, tenant string, node Node) error

	// UpsertNode creates the node when no node has its ID and returns
	// created=true; otherwise, when the stored node has the same label, it
	// replaces the stored node's properties with the node's fields and
	// Properties and returns created=false. An ID stored under another label
	// returns a *NodeIDConflictError and changes nothing. A stored property
	// missing from node.Properties is removed, so the caller's record is
	// authoritative. The stored valid_from is always kept (node.ValidFrom
	// applies only on create), and the supersede state (valid_to,
	// superseded_by) is kept unless node.ValidTo is set. Use it for
	// nodes projected from an authoritative relational row that can change,
	// such as catalog Control nodes on re-import.
	UpsertNode(ctx context.Context, tenant string, node Node) (created bool, err error)
	CreateEdge(ctx context.Context, tenant, sourceID, targetID string, edge Edge) error
	CreateRequiresEdge(ctx context.Context, tenant string, reqEdge RequiresEdge) error
	QueryRelationships(ctx context.Context, tenant string, query RelationshipQuery) ([]Relationship, error)
	Traverse(ctx context.Context, tenant string, query TraversalQuery) ([]Path, error)
	QueryAsOf(ctx context.Context, tenant string, query RelationshipQuery, asOf time.Time) ([]Relationship, error)

	// GetNode retrieves a single node by ID from the tenant's graph.
	// Returns ErrNodeNotFound if no node matches.
	GetNode(ctx context.Context, tenant, nodeID string) (*Node, error)

	// GetEdge retrieves a single edge by ID, including source/target node IDs.
	// Returns ErrEdgeNotFound if no edge matches.
	GetEdge(ctx context.Context, tenant, edgeID string) (*EdgeWithEndpoints, error)

	// BulkCreateEdges creates multiple edges in a single transaction.
	// It is all-or-nothing: on error nothing is persisted and the returned
	// ID slice is nil. On success it returns the input edge IDs in order.
	// An error caused by one edge is a *BulkEdgeError: Index is the
	// zero-based index of the first failing edge, the message begins
	// "bulk create edges [Index]: ", and it wraps the error CreateEdge would
	// return for that edge (ErrNodeNotFound, ErrEdgeExists, a
	// *ReservedPropertyError, ...). A label kind conflict is not a
	// *BulkEdgeError: it belongs to a label, not to one edge, so it is
	// returned as a wrapped *LabelKindConflictError.
	BulkCreateEdges(ctx context.Context, tenant string, edges []BulkEdge) ([]string, error)

	// ExecuteQuery runs a read-only openCypher query against the tenant's graph.
	// Each whole $name token with a matching parameter is replaced by the
	// escaped value as a string literal; other tokens are left unchanged.
	// ExecuteQuery never persists a change. A query with a write clause
	// (CREATE, MERGE, SET, REMOVE, DELETE, DETACH DELETE) returns
	// ErrReadOnlyViolation and leaves the graph unchanged; a driver that
	// cannot execute queries returns ErrNotSupported and changes nothing.
	// agedriver never commits the query's transaction and refuses a query
	// that wrote in it, whatever the clause, without inspecting the query
	// text. It returns ErrInvalidCypher for a syntax error and for a query
	// containing its dollar-quote tag ($cypher$).
	//
	// Each QueryRow holds one QueryValue per item of the query's RETURN
	// clause, in order. agedriver must know the column count before the query
	// runs, so it rejects RETURN * with ErrInvalidCypher; name each returned
	// value instead.
	//
	// The tenant parameter on every GraphDB method is the multi-cluster routing key.
	// A TenantRouter implementing GraphDB can dispatch to per-tenant driver
	// instances connected to dedicated clusters without changing callers.
	ExecuteQuery(ctx context.Context, tenant, cypher string, params map[string]string) ([]QueryRow, error)

	// SupersedeFact sets valid_to on a node or edge, marking it as superseded.
	// Returns true if the entity was found and updated, false if not found.
	SupersedeFact(ctx context.Context, tenant string, req SupersedeRequest) (bool, error)
}
