package agedriver

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/graphdb"
)

// cypherDollarTag is the PostgreSQL dollar-quote tag wrapping Cypher queries
// in ag_catalog.cypher() calls. A tagged dollar-quote prevents content
// containing bare $$ from escaping the SQL string boundary. escapeCypher
// strips this tag from any content as a defense-in-depth measure.
const cypherDollarTag = "$cypher$"

// cypherSQL wraps a Cypher query for graph gn in the ag_catalog.cypher() SQL
// call, dollar-quoted with cypherDollarTag. cols is the AS column list, such
// as "v agtype". The graph name is escaped here; cypher must already be built
// from escaped values and checked identifiers, and cols must be built from
// constants only.
func cypherSQL(gn, cypher, cols string) string {
	return fmt.Sprintf(
		"SELECT * FROM ag_catalog.cypher('%s', "+cypherDollarTag+" %s "+cypherDollarTag+") AS (%s)",
		escapeCypher(gn), cypher, cols,
	)
}

// escapeCypher escapes backslashes and single quotes for Cypher string literals
// and strips the dollar-quote tag to prevent SQL injection via AGE's
// dollar-quoted Cypher embedding. The strip repeats until no tag remains: one
// pass over "$cyp$cypher$her$" leaves "$cypher$" behind. Each pass shortens
// the string, so the loop terminates.
func escapeCypher(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return stripDollarTag(s)
}

// stripDollarTag removes cypherDollarTag until none remains. It is also the
// value AGE stores and returns for a string written through escapeCypher:
// escaping adds only backslashes, which are not part of the tag, so stripping
// before or after escaping removes the same characters.
func stripDollarTag(s string) string {
	for strings.Contains(s, cypherDollarTag) {
		s = strings.ReplaceAll(s, cypherDollarTag, "")
	}
	return s
}

// nodeToAGProperties serializes a Node's fields into a Cypher property map
// string such as {id: 'x', valid_from: '2024-01-01T00:00:00Z'}.
func nodeToAGProperties(n graphdb.Node) string {
	return joinPropertyPairs(nodePropertyPairs(n))
}

// nodeUpsertProperties is the property map UpsertNode assigns to an existing
// node bound to n with SET n = {...}: the node as CreateNode writes it, except
// that valid_from is read from the stored node (a validity start is
// historical, and moving it would hide the node from earlier AsOf reads),
// plus, when ValidTo is unset, SupersedeFact's valid_to and superseded_by read
// from the stored node. AGE evaluates n.<key> before the assignment and drops
// a key whose value is null, so an absent key stays absent.
func nodeUpsertProperties(n graphdb.Node) string {
	pairs := nodePropertyPairs(n)
	for i := range pairs {
		if pairs[i].key == "valid_from" {
			pairs[i].value = "n.valid_from"
		}
	}
	if n.ValidTo == nil {
		pairs = append(pairs,
			propertyPair{"valid_to", "n.valid_to"},
			propertyPair{"superseded_by", "n.superseded_by"},
		)
	}
	return joinPropertyPairs(pairs)
}

// nodePropertyPairs lists the properties a node is stored with, in the order
// nodeToAGProperties writes them: the Node fields, then Properties sorted by
// key, so the generated Cypher is deterministic.
func nodePropertyPairs(n graphdb.Node) []propertyPair {
	pairs := []propertyPair{
		{"id", fmt.Sprintf("'%s'", escapeCypher(n.ID))},
		{"valid_from", fmt.Sprintf("'%s'", escapeCypher(graphdb.FormatTime(n.ValidFrom)))},
	}
	if n.ValidTo != nil {
		pairs = append(pairs, propertyPair{"valid_to", fmt.Sprintf("'%s'", escapeCypher(graphdb.FormatTime(*n.ValidTo)))})
	}
	if n.CreatedBy != "" {
		pairs = append(pairs, propertyPair{"created_by", fmt.Sprintf("'%s'", escapeCypher(n.CreatedBy))})
	}
	if n.CreationMethod != "" {
		pairs = append(pairs, propertyPair{"creation_method", fmt.Sprintf("'%s'", escapeCypher(n.CreationMethod))})
	}
	for _, k := range slices.Sorted(maps.Keys(n.Properties)) {
		pairs = append(pairs, propertyPair{escapeCypher(k), cypherValue(n.Properties[k])})
	}
	return pairs
}

// joinPropertyPairs renders pairs as a Cypher map literal.
func joinPropertyPairs(pairs []propertyPair) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.key + ": " + p.value
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// edgeToAGProperties serializes an Edge's fields into a Cypher property map.
func edgeToAGProperties(e graphdb.Edge) string {
	return joinPropertyPairs(edgePropertyPairs(e))
}

// propertyPair is one escaped Cypher map entry: key is safe to splice as a
// map key and value is a Cypher literal.
type propertyPair struct{ key, value string }

// edgePropertyPairs lists the properties an edge is stored with, in the order
// edgeToAGProperties writes them.
func edgePropertyPairs(e graphdb.Edge) []propertyPair {
	pairs := []propertyPair{
		{"id", fmt.Sprintf("'%s'", escapeCypher(e.ID))},
		{"valid_from", fmt.Sprintf("'%s'", escapeCypher(graphdb.FormatTime(e.ValidFrom)))},
	}
	if e.ValidTo != nil {
		pairs = append(pairs, propertyPair{"valid_to", fmt.Sprintf("'%s'", escapeCypher(graphdb.FormatTime(*e.ValidTo)))})
	}
	if e.DeterminedBy != "" {
		pairs = append(pairs, propertyPair{"determined_by", fmt.Sprintf("'%s'", escapeCypher(e.DeterminedBy))})
	}
	if e.DeterminationType != "" {
		pairs = append(pairs, propertyPair{"determination_type", fmt.Sprintf("'%s'", escapeCypher(e.DeterminationType))})
	}
	if e.Confidence != 0 {
		pairs = append(pairs, propertyPair{"confidence", fmt.Sprintf("%g", e.Confidence)})
	}
	if e.Supersedes != "" {
		pairs = append(pairs, propertyPair{"supersedes", fmt.Sprintf("'%s'", escapeCypher(e.Supersedes))})
	}
	for _, k := range slices.Sorted(maps.Keys(e.Properties)) {
		pairs = append(pairs, propertyPair{escapeCypher(k), cypherValue(e.Properties[k])})
	}
	return pairs
}

// cypherValue formats a Go value as a Cypher literal.
func cypherValue(v any) string {
	switch val := v.(type) {
	case string:
		return fmt.Sprintf("'%s'", escapeCypher(val))
	case float64:
		return fmt.Sprintf("%g", val)
	case float32:
		return fmt.Sprintf("%g", val)
	case int:
		return fmt.Sprintf("%d", val)
	case int64:
		return fmt.Sprintf("%d", val)
	case bool:
		if val {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprintf("'%s'", escapeCypher(fmt.Sprintf("%v", val)))
	}
}

// paramToken matches a $name parameter reference in an openCypher query.
var paramToken = regexp.MustCompile(`\$[A-Za-z_][A-Za-z0-9_]*`)

// substituteParams replaces each whole $name token that has a matching
// parameter with the escaped value as a Cypher string literal. Tokens with
// no matching parameter are left unchanged, so $id never rewrites part of
// $id2, and inserted values are never substituted again.
func substituteParams(cypher string, params map[string]string) string {
	return paramToken.ReplaceAllStringFunc(cypher, func(tok string) string {
		v, ok := params[tok[1:]]
		if !ok {
			return tok
		}
		return "'" + escapeCypher(v) + "'"
	})
}

// maxReturnColumns is PostgreSQL's limit on the columns a query can return
// (MaxTupleAttributeNumber); a longer AS list would fail there anyway.
const maxReturnColumns = 1664

// returnColumns counts the result columns of a caller-written query: the
// items of its last top-level RETURN clause, which is the number of columns
// AGE requires in the AS list of the wrapping SQL. Text in string literals,
// backtick identifiers and comments, and anything nested in (), [] or {}, is
// ignored; the items end at a top-level ORDER BY, SKIP, LIMIT, UNION or ";".
// A query with no top-level RETURN counts as one column.
//
// The count only sizes the AS list, which ExecuteQuery builds from constants:
// a miscount makes AGE refuse the query (SQLSTATE 42804), it cannot widen what
// the query reads. RETURN * is refused because its width depends on the
// query's variables, and so is unterminated quoting, whose extent is unknown.
func returnColumns(cypher string) (int, error) {
	var (
		count, depth int
		inReturn     bool
		item         strings.Builder // the current item's top-level text, without spaces
	)
	endItem := func() error {
		s := strings.ToUpper(item.String())
		item.Reset()
		if s == "*" || (count == 1 && s == "DISTINCT*") {
			return fmt.Errorf("%w: the query returns *, whose number of columns is unknown before it runs. Name each returned value instead of *, for example RETURN n, m",
				graphdb.ErrInvalidCypher)
		}
		return nil
	}
	unterminated := fmt.Errorf("%w: the query has an unterminated string literal, backtick identifier or block comment. Close it",
		graphdb.ErrInvalidCypher)
	// Bytes of non-ASCII characters are word bytes, so a keyword is never
	// found inside a non-ASCII identifier such as çlimit.
	isWordByte := func(c byte) bool {
		return c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') || c >= 0x80
	}
	// A word is not a keyword when it is a property (n.limit), a parameter
	// ($limit) or a label (n:Limit, n: Limit).
	isKeywordPosition := func(i int) bool {
		if i > 0 && (isWordByte(cypher[i-1]) || cypher[i-1] == '.' || cypher[i-1] == '$') {
			return false
		}
		return !strings.HasSuffix(strings.TrimRight(cypher[:i], " \t\n\r\f\v"), ":")
	}

	for i := 0; i < len(cypher); {
		c := cypher[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(cypher) && cypher[j] != c {
				if cypher[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			if j >= len(cypher) {
				return 0, unterminated
			}
			if inReturn && depth == 0 {
				item.WriteByte('x')
			}
			i = j + 1
			continue
		case strings.HasPrefix(cypher[i:], "//"):
			nl := strings.IndexByte(cypher[i:], '\n')
			if nl < 0 {
				i = len(cypher)
			} else {
				i += nl + 1
			}
			continue
		case strings.HasPrefix(cypher[i:], "/*"):
			end := strings.Index(cypher[i+2:], "*/")
			if end < 0 {
				return 0, unterminated
			}
			i += 2 + end + 2
			continue
		case c == '(' || c == '[' || c == '{':
			if inReturn && depth == 0 {
				item.WriteByte('x')
			}
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case depth != 0:
		case isWordByte(c) && isKeywordPosition(i):
			j := i
			for j < len(cypher) && isWordByte(cypher[j]) {
				j++
			}
			word := cypher[i:j]
			switch strings.ToUpper(word) {
			case "RETURN":
				inReturn, count = true, 1
				item.Reset()
			case "ORDER", "SKIP", "LIMIT", "UNION":
				if inReturn {
					if err := endItem(); err != nil {
						return 0, err
					}
					inReturn = false
				}
			default:
				if inReturn {
					item.WriteString(word)
				}
			}
			i = j
			continue
		case c == ',':
			if inReturn {
				if err := endItem(); err != nil {
					return 0, err
				}
				count++
			}
		case c == ';':
			if inReturn {
				if err := endItem(); err != nil {
					return 0, err
				}
				inReturn = false
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
		default:
			if inReturn {
				item.WriteByte(c)
			}
		}
		i++
	}
	if inReturn {
		if err := endItem(); err != nil {
			return 0, err
		}
	}
	if count == 0 {
		return 1, nil
	}
	if count > maxReturnColumns {
		return 0, fmt.Errorf("%w: the query returns %d values, but PostgreSQL returns at most %d columns. Return fewer values, for example by collecting them into a list",
			graphdb.ErrInvalidCypher, count, maxReturnColumns)
	}
	return count, nil
}

// missingGraphPattern matches Apache AGE's error for a cypher() call naming
// a graph that does not exist. It matches the wording, not the graph name, so
// it does not depend on how AGE renders the name. graphdb.CheckTenant caps
// tenant IDs at 52 characters, so graphName(tenant) always fits PostgreSQL's
// 63-byte identifier limit and is never truncated. The quoted-name group is
// restricted to non-quote characters so a message like `graph "g" exists but
// label "foo" does not exist` is not misclassified as a missing-graph error.
//
// The match is on text because AGE reports a missing graph as SQLSTATE 3F000
// (invalid_schema_name), which PostgreSQL also raises for any other missing
// schema, so the code alone cannot identify it. Reading the code would also
// tie this package, which talks to PostgreSQL only through database/sql, to
// the pgx driver. graphdb_integration_bdd_test.go pins both the message and
// the code against a real AGE, so an AGE upgrade that changes either fails
// there first.
var missingGraphPattern = regexp.MustCompile(`graph "[^"]*" does not exist`)

// classifyErr replaces AGE's missing-graph error with one wrapping
// graphdb.ErrGraphNotFound, so callers can map it without parsing AGE
// messages. The returned error names the tenant the caller passed and drops
// AGE's text, which names the internal graph and a SQLSTATE and would reach
// RPC clients through the NOT_FOUND message. AGE's error is recorded on the
// span in ctx instead, for operators; the tenant was validated by
// graphdb.CheckTenant before any query ran, so the graph name it carries is
// safe for telemetry. Other errors, and nil, pass through unchanged.
func classifyErr(ctx context.Context, tenant string, err error) error {
	if err != nil && missingGraphPattern.MatchString(err.Error()) {
		trace.SpanFromContext(ctx).RecordError(err)
		return fmt.Errorf("graph for tenant %q does not exist; create the tenant (or call CreateGraph) before using its graph: %w", tenant, graphdb.ErrGraphNotFound)
	}
	return err
}

// sqlstateReadOnlyTransaction is the SQLSTATE of a write PostgreSQL's
// read-only transaction refused. pkg/db.IsPgErrorCode reads SQLSTATEs through
// the SQLState() method, so this package still depends only on database/sql.
const sqlstateReadOnlyTransaction = "25006"

// callerQueryFaults lists the SQLSTATEs that, on ExecuteQuery's path, only the
// caller's query text can cause, with the fixed message each gets. The wrapping
// SQL is built from constants (the graph name, the AS list of agtype columns)
// and contains no column or function references, so the driver cannot
// trigger an undefined function or column, a repeated variable, a grouping
// error or an unsupported feature; Apache AGE raises the data exceptions (22xxx)
// while evaluating the query's own expressions and parsing its own text.
// 42804 stays out on purpose: AGE raises it when the AS list's column count
// differs from the RETURN items, and the driver computes that count itself.
// Connection, resource, privilege, undefined-table and transaction-state
// classes stay out too: they say the infrastructure failed, not the query.
var callerQueryFaults = []struct{ sqlstate, message string }{
	{"42601", "the query has a syntax error and was not run. Check it against the openCypher that Apache AGE supports, correct it, and send it again"},
	{"42883", "the query calls a function that Apache AGE does not have and was not run. Check the function's name and spelling against the functions AGE supports, correct it, and send it again"},
	{"42703", "the query uses a variable, property or field that is not defined where it is used and was not run. Introduce the variable in a MATCH or WITH clause before using it, correct the query, and send it again"},
	{"42712", "the query declares the same variable more than once and was not run. Give each variable its own name, correct the query, and send it again"},
	{"42P10", "the query uses a variable or clause in a position Apache AGE does not allow and was not run. Check where each variable is used, correct the query, and send it again"},
	{"42803", "the query mixes aggregated and non-aggregated values and was not run. Return only aggregates, or group by the other values with WITH, correct the query, and send it again"},
	{"0A000", "the query uses an openCypher feature that Apache AGE does not support. Rewrite it without that feature and send it again"},
	{"22023", "the query failed because a function was given an argument it cannot use. Check the argument values and types, correct the query, and send it again"},
	{"22P02", "the query failed because a value is not valid for the type it was used as. Check the value, correct the query, and send it again"},
	{"22003", "the query failed because a number is out of range. Use values that fit, correct the query, and send it again"},
	{"22012", "the query failed because it divides by zero. Guard the divisor, correct the query, and send it again"},
}

// errQueryWrites is ExecuteQuery's refusal of a query that writes, whether
// PostgreSQL refused the write (25006) or the transaction-ID check caught it.
var errQueryWrites = fmt.Errorf("%w: the query writes to the graph, but ExecuteQuery is read-only; write with CreateNode, CreateEdge, BulkCreateEdges or SupersedeFact instead",
	graphdb.ErrReadOnlyViolation)

// classifyQueryErr maps an error from running a caller's ExecuteQuery query
// to the sentinel the caller can act on, by SQLSTATE: 25006 (a write the
// read-only transaction refused) to graphdb.ErrReadOnlyViolation, and each
// SQLSTATE in callerQueryFaults to graphdb.ErrInvalidCypher. All get a fixed
// message: PostgreSQL's text can name the internal graph and reaches RPC
// clients verbatim through those codes, so it is recorded on the span in ctx
// instead, for operators. Any other error goes through classifyErr.
func classifyQueryErr(ctx context.Context, tenant string, err error) error {
	if db.IsPgErrorCode(err, sqlstateReadOnlyTransaction) {
		trace.SpanFromContext(ctx).RecordError(err)
		return errQueryWrites
	}
	for _, fault := range callerQueryFaults {
		if db.IsPgErrorCode(err, fault.sqlstate) {
			trace.SpanFromContext(ctx).RecordError(err)
			return fmt.Errorf("%w: %s", graphdb.ErrInvalidCypher, fault.message)
		}
	}
	return classifyErr(ctx, tenant, err)
}
