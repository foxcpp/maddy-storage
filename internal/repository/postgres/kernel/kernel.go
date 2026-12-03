// Package kernel holds the PostgreSQL primitives the PostgreSQL repository
// kernels share: binary-UUID literals, timestamp literals, the case-insensitive
// LIKE, typed NULLs, value lists and the native FILTER aggregate.
//
// Everything here is genuinely per-dialect (the SQLite twin lives in
// internal/repository/sqlite/jet_helpers.go). Primitives whose two bodies would
// be identical are not here: they live in foldercore or internal/pkg/numconv,
// per the three-tier rule in core-contracts.md.
package kernel

import (
	"time"

	"uuid"

	ps "github.com/go-jet/jet/v2/postgres"
)

// ULID renders a UUID as the dialect's 16-byte binary literal. PostgreSQL uses
// bytea (design D3); the SQLite twin is j.Blob(id[:]).
func ULID(id uuid.UUID) ps.ByteaExpression {
	return ps.Bytea(id[:])
}

// ULIDList renders UUIDs for an IN (...) list.
func ULIDList(ids []uuid.UUID) []ps.Expression {
	res := make([]ps.Expression, len(ids))
	for i, id := range ids {
		res[i] = ULID(id)
	}
	return res
}

// Timestamp renders a time.Time as a "timestamp without time zone" literal.
//
// It must be postgres.TimestampT and never RawTimestamp: RawTimestamp sends the
// underlying time.Time, which pgx types as timestamptz, re-introducing the
// timezone shift the schema deliberately avoids (design D3/D4).
func Timestamp(t time.Time) ps.TimestampExpression {
	return ps.TimestampT(t)
}

// LikeEscape builds "(col ILIKE pattern ESCAPE '<esc>')". jet has no native
// ESCAPE support in either dialect, so this keeps the RawBool form the SQLite
// twin uses and only swaps LIKE for ILIKE (design D5).
//
// The escape character is concatenated into the SQL text because it is a
// constant, not data; only the pattern goes through RawArgs. Note the
// pre-existing trap: col.TableName() is empty for a standalone column, producing
// "(.name ILIKE ...)" -- every call site passes a generated-table column.
func LikeEscape(col ps.Column, pattern, escape string) ps.BoolExpression {
	return ps.RawBool(
		"("+col.TableName()+"."+col.Name()+" ILIKE #pattern ESCAPE '"+escape+"')",
		ps.RawArgs{"#pattern": pattern},
	)
}

// StringValues renders strings for an IN (...) list.
func StringValues(ss []string) []ps.Expression {
	res := make([]ps.Expression, len(ss))
	for i, s := range ss {
		res[i] = ps.String(s)
	}
	return res
}

// IntValues renders integers for an IN (...) list.
func IntValues[T ~uint32 | ~int](vals []T) []ps.Expression {
	res := make([]ps.Expression, len(vals))
	for i, v := range vals {
		res[i] = ps.Int(int64(v))
	}
	return res
}

// NullBytea is a typed SQL NULL for a bytea column: CAST(NULL) AS bytea. The
// cast keeps "IS NULL"-style nullable writes and comparisons unambiguous.
func NullBytea() ps.ByteaExpression {
	return ps.ByteaExp(ps.NULL)
}

// NullInteger is a typed SQL NULL for a bigint column: CAST(NULL) AS bigint.
//
// The cast must name the column's real type. Every quota column is bigint, so
// AS_INTEGER would produce a NULL of the wrong type, and a statement that mixes
// it with bigint values (a COALESCE, a UNION, a comparison) would then be typed
// by the integer arm rather than the column's own type.
func NullInteger() ps.IntegerExpression {
	return ps.CAST(ps.NULL).AS_BIGINT()
}

// Greatest is the two-argument scalar max. PostgreSQL spells it GREATEST and
// it returns the bare jet.Expression, so every use site needs the IntExp
// wrapper; naming the wrapper here keeps that from being forgotten.
//
// It is variadic over ps.Expression because the searcher's aggregate site
// passes MAX(a)/MAX(b), and MAX returns the bare jet.Expression rather than an
// IntegerExpression. Callers pass ready-made expressions and must not nest a
// second IntExp around the result.
func Greatest(values ...ps.Expression) ps.IntegerExpression {
	if len(values) < 2 {
		// GREATEST(a) is legal SQL but meaningless for a max of two columns;
		// a one-argument call is a mistake at the call site.
		panic("kernel: Greatest needs at least two values")
	}
	return ps.IntExp(ps.GREATEST(values[0], values[1:]...))
}

// FilteredAggregate renders "agg FILTER (WHERE cond)". Neither dialect's jet
// has a builder for it; PostgreSQL has supported the syntax natively since 9.4.
//
// https://github.com/go-jet/jet/issues/356
type FilteredAggregate struct {
	agg ps.Expression
}

// WHERE renders the FILTER (WHERE cond) suffix.
func (f *FilteredAggregate) WHERE(cond ps.BoolExpression) ps.Expression {
	return ps.CustomExpression(f.agg, ps.Token("FILTER (WHERE"), cond, ps.Token(")"))
}

// FILTER wraps an aggregate in a FILTER (WHERE ...) clause builder.
func FILTER(agg ps.Expression) *FilteredAggregate {
	return &FilteredAggregate{agg}
}
