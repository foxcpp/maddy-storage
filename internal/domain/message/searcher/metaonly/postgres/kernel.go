package metaonlypostgres

import (
	"time"

	"uuid"

	metaonlycore "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/core"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	ps "github.com/go-jet/jet/v2/postgres"
)

// kern is the PostgreSQL dialect kernel the shared metaonlycore predicate
// translation calls into.
var kern = searcherKernel{}

// searcherKernel implements metaonlycore.Kernel for PostgreSQL. ULID and the
// NULL/escape primitives come from the shared kernel package.
type searcherKernel struct{}

func (searcherKernel) ULID(id uuid.UUID) ps.ByteaExpression {
	return postgres.ULID(id)
}

func (searcherKernel) LikeEscape(col ps.Column, pattern, escape string) ps.BoolExpression {
	return postgres.LikeEscape(col, pattern, escape)
}

func (searcherKernel) NullBytea() ps.ByteaExpression {
	return postgres.NullBytea()
}

// DateOnlyGtEq compares calendar dates in the value's own offset.
//
// The columns are "timestamp without time zone" and hold the wall-clock value
// the client appended, offset included only as text, so ::date drops the time
// without converting zones. CAST is required because TimestampExpression has no
// AS_DATE method of its own.
//
// ps.TimestampT must be used for the bound: RawTimestamp would send timestamptz
// and shift the calendar day, which is the exact bug this predicate avoids.
func (searcherKernel) DateOnlyGtEq(col ps.TimestampExpression, bound time.Time) ps.BoolExpression {
	return ps.CAST(col).AS_DATE().GT_EQ(ps.CAST(ps.TimestampT(bound)).AS_DATE())
}

// DateOnlyLt is DateOnlyGtEq with the comparison reversed.
func (searcherKernel) DateOnlyLt(col ps.TimestampExpression, bound time.Time) ps.BoolExpression {
	return ps.CAST(col).AS_DATE().LT(ps.CAST(ps.TimestampT(bound)).AS_DATE())
}

// InstantGt compares the stored instant.
func (searcherKernel) InstantGt(col ps.TimestampExpression, bound time.Time) ps.BoolExpression {
	return col.GT(ps.TimestampT(bound))
}

// InstantLt is InstantGt with the comparison reversed.
func (searcherKernel) InstantLt(col ps.TimestampExpression, bound time.Time) ps.BoolExpression {
	return col.LT(ps.TimestampT(bound))
}

// SentDate is the parsed envelope date, falling back to received_at when the
// envelope carried no usable date.
//
// The envelope_date column stores a zero date verbatim and filters must discard
// it; the sentinel is a timestamp (no time zone) on both sides.
func (searcherKernel) SentDate() ps.TimestampExpression {
	return ps.TimestampExp(ps.COALESCE(
		ps.NULLIF(table.Messages.EnvelopeDate, ps.TimestampT(time.Time{})),
		table.Messages.ReceivedAt,
	))
}

// Greatest is the two-argument scalar max. PostgreSQL spells it GREATEST; the
// IntExp wrapper lives inside kernel.Greatest and must not be nested again.
func (searcherKernel) Greatest(values ...ps.Expression) ps.IntegerExpression {
	return postgres.Greatest(values...)
}

// HasAllFlags builds the correlated EXISTS subquery matching a message that
// carries every one of flags.
//
// The subquery is correlated on folder_entries.message_id rather than
// messages.id: the column values are equal for any row that survives the
// messages join, but using the folder_entries column keeps the subquery
// answerable when messages is not joined at all.
func (searcherKernel) HasAllFlags(cols metaonlycore.Columns, flags []string) ps.BoolExpression {
	return ps.EXISTS(
		ps.SELECT(cols.FlagMessageID).
			FROM(table.MessageFlags).
			WHERE(cols.FlagMessageID.EQ(cols.EntryMessageID).
				AND(metaonlycore.FlagsInCond(cols, flags))).
			GROUP_BY(cols.FlagMessageID).
			HAVING(ps.COUNT(ps.STAR).EQ(ps.Int(int64(len(flags))))),
	)
}

// HasAnyFlag builds the correlated EXISTS subquery matching a message that
// carries at least one of flags.
func (searcherKernel) HasAnyFlag(cols metaonlycore.Columns, flags []string) ps.BoolExpression {
	return ps.EXISTS(
		ps.SELECT(cols.FlagMessageID).
			FROM(table.MessageFlags).
			WHERE(cols.FlagMessageID.EQ(cols.EntryMessageID).
				AND(metaonlycore.FlagsInCond(cols, flags))),
	)
}

var _ metaonlycore.Kernel = searcherKernel{}
