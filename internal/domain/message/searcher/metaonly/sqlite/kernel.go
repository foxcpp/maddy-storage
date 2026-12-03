package searchersqlite

import (
	"time"
	"uuid"

	foldercore "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	metaonlycore "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/core"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
)

// searcherKernel is the SQLite implementation of foldercore.Kernel and
// metaonlycore.Kernel. The shared VisibleAt/SeqNumsWhere predicates take the
// first; the condition translation takes the second.
type searcherKernel struct{}

func (searcherKernel) ULID(id uuid.UUID) j.BlobExpression {
	return sqlite.ULID(id)
}

func (searcherKernel) LikeEscape(col j.Column, pattern, escape string) j.BoolExpression {
	return sqlite.LikeEscape(col, pattern, escape)
}

func (searcherKernel) NullBytea() j.BlobExpression {
	return j.BlobExp(j.NULL)
}

var _ foldercore.Kernel = searcherKernel{}

// DateOnlyGtEq compares calendar dates by taking the date part of the stored
// value verbatim.
//
// substr is used rather than DATE(): DATE() converts to UTC, so a message sent
// at 2007-03-26T00:00:00+03:00 would compare as 2007-03-25 and land in the
// wrong day across every timezone boundary.
func (searcherKernel) DateOnlyGtEq(col j.TimestampExpression, bound time.Time) j.BoolExpression {
	return j.StringExp(j.Func("substr", col, j.Int(1), j.Int(10))).
		GT_EQ(j.StringExp(j.Func("substr", sqlite.Timestamp(bound), j.Int(1), j.Int(10))))
}

// DateOnlyLt is DateOnlyGtEq with the comparison reversed.
func (searcherKernel) DateOnlyLt(col j.TimestampExpression, bound time.Time) j.BoolExpression {
	return j.StringExp(j.Func("substr", col, j.Int(1), j.Int(10))).
		LT(j.StringExp(j.Func("substr", sqlite.Timestamp(bound), j.Int(1), j.Int(10))))
}

// InstantGt compares the stored instant, timezone included.
func (searcherKernel) InstantGt(col j.TimestampExpression, bound time.Time) j.BoolExpression {
	return col.GT(sqlite.Timestamp(bound))
}

// InstantLt is InstantGt with the comparison reversed.
func (searcherKernel) InstantLt(col j.TimestampExpression, bound time.Time) j.BoolExpression {
	return col.LT(sqlite.Timestamp(bound))
}

// SentDate is the parsed envelope date, falling back to received_at when the
// envelope carried no usable date.
//
// The envelope_date column stores a zero date verbatim (the sent-date sort
// needs to order it first, exactly as the JSON text did), so filters must
// explicitly discard it here. Binding the sentinel as a parameter keeps the
// comparison in jet's timestamp representation instead of relying on how
// SQLite happens to render year 1.
func (searcherKernel) SentDate() j.TimestampExpression {
	return j.TimestampExp(j.COALESCE(
		j.NULLIF(table.Messages.EnvelopeDate, zeroTimestamp()),
		table.Messages.ReceivedAt,
	))
}

// Greatest is the two-argument scalar max; SQLite spells it max().
func (searcherKernel) Greatest(values ...j.Expression) j.IntegerExpression {
	return j.IntExp(j.Func("max", values...))
}

// HasAllFlags builds the correlated EXISTS subquery matching a message that
// carries every one of flags.
//
// The subquery is correlated on folder_entries.message_id rather than
// messages.id: the column values are equal for any row that survives the
// messages join, but using the folder_entries column keeps the subquery
// answerable when messages is not joined at all.
func (searcherKernel) HasAllFlags(cols metaonlycore.Columns, flags []string) j.BoolExpression {
	return j.EXISTS(
		j.SELECT(cols.FlagMessageID).
			FROM(table.MessageFlags).
			WHERE(cols.FlagMessageID.EQ(cols.EntryMessageID).
				AND(metaonlycore.FlagsInCond(cols, flags))).
			GROUP_BY(cols.FlagMessageID).
			HAVING(j.COUNT(j.STAR).EQ(j.Int(int64(len(flags))))),
	)
}

// HasAnyFlag builds the correlated EXISTS subquery matching a message that
// carries at least one of flags.
func (searcherKernel) HasAnyFlag(cols metaonlycore.Columns, flags []string) j.BoolExpression {
	return j.EXISTS(
		j.SELECT(cols.FlagMessageID).
			FROM(table.MessageFlags).
			WHERE(cols.FlagMessageID.EQ(cols.EntryMessageID).
				AND(metaonlycore.FlagsInCond(cols, flags))),
	)
}

var _ metaonlycore.Kernel = searcherKernel{}

// zeroTimestamp is time.Time{} as written by the repository, used to recognise
// an unparsed envelope date.
func zeroTimestamp() j.TimestampExpression {
	return sqlite.Timestamp(time.Time{})
}
