package searchersqlite

import (
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
)

func orderBy(e j.Expression, reverse bool) j.OrderByClause {
	if reverse {
		return e.DESC()
	}
	return e.ASC()
}

// envelopeKey sorts by a denormalized envelope column, messages without the
// value go first regardless of the direction.
func envelopeKey(column j.Column, reverse bool) j.OrderByClause {
	return orderBy(column, reverse).NULLS_FIRST()
}

func sortKeyAsOrderBy(key searcher.SortKey) j.OrderByClause {
	switch key.Field {
	case searcher.SortReceivedAt:
		return orderBy(table.Messages.ReceivedAt, key.Reverse)
	case searcher.SortCC:
		return envelopeKey(table.Messages.CcAddr, key.Reverse)
	case searcher.SortFrom:
		return envelopeKey(table.Messages.FromAddr, key.Reverse)
	case searcher.SortTo:
		return envelopeKey(table.Messages.ToAddr, key.Reverse)
	case searcher.SortDisplayFrom:
		return envelopeKey(table.Messages.FromName, key.Reverse)
	case searcher.SortDisplayTo:
		return envelopeKey(table.Messages.ToName, key.Reverse)
	case searcher.SortDate:
		return orderBy(
			j.COALESCE(table.Messages.EnvelopeDate, table.Messages.ReceivedAt),
			key.Reverse,
		)
	case searcher.SortSize:
		return orderBy(table.Messages.TotalSize, key.Reverse)
	default:
		panic("unexpected sort field")
	}
}

// orderClauses returns ORDER BY terms, entries with equal keys are ordered by
// UID.
func orderClauses(keys []searcher.SortKey) []j.OrderByClause {
	clauses := make([]j.OrderByClause, 0, len(keys)+1)
	for _, k := range keys {
		clauses = append(clauses, sortKeyAsOrderBy(k))
	}
	return append(clauses, table.FolderEntries.UID.ASC())
}
