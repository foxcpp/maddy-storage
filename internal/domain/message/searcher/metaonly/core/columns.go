package metaonlycore

import (
	"time"

	foldercore "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	j "github.com/go-jet/jet/v2/sqlite"
)

// Columns is the subset of messages/folder_entries/message_flags the shared
// predicates and order keys read. Generated columns are aliased identically by
// both dialect packages, so either table package can fill it.
//
// The denormalized envelope address columns are here because the sort keys read
// them: a jet Column exposes no way back to its owning table, so the only way
// SortKeyAsOrderBy can address them without naming a dialect table is to
// receive them.
type Columns struct {
	Entries        foldercore.EntryColumns // FolderID, MessageID, UID, ModSeq, ...
	EnvelopeDate   j.ColumnTimestamp
	ReceivedAt     j.ColumnTimestamp
	UpdatedAt      j.ColumnInteger
	TotalSize      j.ColumnInteger
	MsgModseq      j.ColumnInteger // messages.modseq
	Flag           j.ColumnString  // message_flags.flag
	FlagMessageID  j.ColumnBlob    // message_flags.message_id
	EntryMessageID j.ColumnBlob    // folder_entries.message_id

	// Denormalized envelope columns, read only by the sort keys.
	FromAddr, FromName j.ColumnString
	ToAddr, ToName     j.ColumnString
	CcAddr             j.ColumnString
}

// DBHelpers is the per-dialect part: binary-UUID literals, calendar-date
// comparison, instant comparison, the sent-date fallback expression, and the
// two-argument scalar max.
//
// foldercore.DBHelpers is embedded for UUID alone: the folder-id condition needs a
// dialect's 16-byte binary UUID literal, and no shared jet type can produce one
// (each repository already implements it for foldercore).
type DBHelpers interface {
	foldercore.DBHelpers

	// DateOnlyGtEq / DateOnlyLt compare calendar dates in the value's own
	// offset, ignoring time and timezone.
	DateOnlyGtEq(col j.TimestampExpression, bound time.Time) j.BoolExpression
	DateOnlyLt(col j.TimestampExpression, bound time.Time) j.BoolExpression
	// InstantGt / InstantLt compare instants.
	InstantGt(col j.TimestampExpression, bound time.Time) j.BoolExpression
	InstantLt(col j.TimestampExpression, bound time.Time) j.BoolExpression
	// SentDate is COALESCE(NULLIF(envelope_date, zero), received_at): the
	// envelope date when parsed, otherwise the receipt time.
	SentDate() j.TimestampExpression
	// Greatest is the two-argument scalar max: max(a,b) on SQLite, GREATEST on
	// PostgreSQL. Returns IntegerExpression because callers use it in SET/WHERE.
	Greatest(values ...j.Expression) j.IntegerExpression
	// HasAnyFlag / HasAllFlags build the correlated EXISTS subquery over
	// message_flags. Their predicate body is shared (FlagsInCond), but the FROM
	// clause needs the dialect's own table type, which is why they cannot be
	// plain core functions.
	HasAnyFlag(cols Columns, flags []string) j.BoolExpression
	HasAllFlags(cols Columns, flags []string) j.BoolExpression
}
