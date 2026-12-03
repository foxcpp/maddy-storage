package metaonlycore

import (
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	j "github.com/go-jet/jet/v2/sqlite"
)

// OrderBy renders an ascending or descending order key.
func OrderBy(e j.Expression, reverse bool) j.OrderByClause {
	if reverse {
		return e.DESC()
	}
	return e.ASC()
}

// EnvelopeKey sorts by a denormalized envelope column, messages without the
// value go first regardless of the direction.
func EnvelopeKey(column j.Column, reverse bool) j.OrderByClause {
	return OrderBy(column, reverse).NULLS_FIRST()
}

// SortKeyAsOrderBy translates one sort key to its ORDER BY term.
func SortKeyAsOrderBy(key searcher.SortKey, cols Columns) j.OrderByClause {
	switch key.Field {
	case searcher.SortReceivedAt:
		return OrderBy(cols.ReceivedAt, key.Reverse)
	case searcher.SortCC:
		return EnvelopeKey(cols.CcAddr, key.Reverse)
	case searcher.SortFrom:
		return EnvelopeKey(cols.FromAddr, key.Reverse)
	case searcher.SortTo:
		return EnvelopeKey(cols.ToAddr, key.Reverse)
	case searcher.SortDisplayFrom:
		return EnvelopeKey(cols.FromName, key.Reverse)
	case searcher.SortDisplayTo:
		return EnvelopeKey(cols.ToName, key.Reverse)
	case searcher.SortDate:
		return OrderBy(
			j.COALESCE(cols.EnvelopeDate, cols.ReceivedAt),
			key.Reverse,
		)
	case searcher.SortSize:
		return OrderBy(cols.TotalSize, key.Reverse)
	default:
		panic("unexpected sort field")
	}
}

// OrderClauses returns ORDER BY terms, entries with equal keys are ordered by
// UID.
func OrderClauses(keys []searcher.SortKey, cols Columns) []j.OrderByClause {
	clauses := make([]j.OrderByClause, 0, len(keys)+1)
	for _, k := range keys {
		clauses = append(clauses, SortKeyAsOrderBy(k, cols))
	}
	return append(clauses, cols.Entries.UID.ASC())
}
