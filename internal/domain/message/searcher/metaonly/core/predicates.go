package metaonlycore

import (
	"context"
	"slices"
	"strings"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	foldercore "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	j "github.com/go-jet/jet/v2/sqlite"
)

// AndExpression joins conditions, returns nil if there are none.
func AndExpression(conds []j.BoolExpression) j.BoolExpression {
	if len(conds) == 0 {
		return nil
	}

	res := conds[0]
	for _, c := range conds[1:] {
		res = res.AND(c)
	}
	return res
}

// CondMaxUID returns the highest UID the condition can match, or 0 when it does
// not limit UIDs. Ranges expressed in sequence numbers are ignored: their
// values are positions, not UIDs, and using them as a UID bound would drop rows.
func CondMaxUID(cond *searcher.Cond) uint32 {
	var res uint32
	for _, rang := range cond.NumericIDs {
		if rangMaxUID := rang.MaxUID(); res == 0 || rangMaxUID > res {
			res = rangMaxUID
		}
	}
	return res
}

// RangeConds returns nil if the range does not limit anything.
//
// The column is chosen by the caller: folder_entries.uid for a UID range, or
// the seqnums.seq column when rang.SeqNum asks for a sequence-number range.
func RangeConds(rang folder.Range, col j.ColumnInteger) j.BoolExpression {
	return foldercore.RangeConds(rang, col)
}

// FlagsInCond is the shared body of the flag predicates: it matches the
// message_flags rows carrying any of the named flags, case-insensitively.
//
// The EXISTS query itself is built by each repository (DBHelpers.HasAllFlags /
// HasAnyFlag) because its FROM clause needs the dialect's readable-table type.
// Those subqueries are correlated on folder_entries.message_id rather than
// messages.id: the column values are equal for any row that survives the
// messages join, but using the folder_entries column keeps the subquery
// answerable when messages is not joined at all.
func FlagsInCond(cols Columns, flags []string) j.BoolExpression {
	lower := make([]j.Expression, len(flags))
	for i, f := range flags {
		lower[i] = j.String(strings.ToLower(f))
	}
	return j.LOWER(cols.Flag).IN(lower...)
}

// AggregateNeedsMessages reports whether the aggregated query reads any
// messages column in its projections.
func AggregateNeedsMessages(cond *searcher.Cond, opts searcher.Opts) bool {
	if opts.ReturnModSeq || opts.ReturnTotalSize {
		return true
	}
	return CondNeedsMessages(cond)
}

// CondNeedsMessages reports whether evaluating the condition reads a messages
// column. Flag subqueries are correlated on folder_entries.message_id, which
// is a folder_entries column, so they do not count.
func CondNeedsMessages(cond *searcher.Cond) bool {
	if cond == nil {
		return false
	}

	if !cond.SentAfter.IsZero() || !cond.SentBefore.IsZero() ||
		!cond.ReceivedAfter.IsZero() || !cond.ReceivedBefore.IsZero() ||
		!cond.UpdatedGt.IsZero() || !cond.UpdatedLt.IsZero() ||
		cond.SizeGt != 0 || cond.SizeLt != 0 ||
		cond.ModSeqGte != 0 {
		return true
	}

	if slices.ContainsFunc(cond.Not, CondNeedsMessages) {
		return true
	}
	for _, or := range cond.Or {
		if slices.ContainsFunc(or, CondNeedsMessages) {
			return true
		}
	}

	return false
}

// RecentUIDs returns the UIDs of the messages marked recent in the context's
// recent set, or nil when there is none.
func RecentUIDs(ctx context.Context) []int {
	set, ok := recent.SetFromContext(ctx)
	if !ok || set.Empty() {
		return nil
	}
	return set.AsIMAPUIDList()
}

// JoinConds translates the condition to the list of ANDed expressions, seq is
// the sequence number column of the query (nil if not joined).
func JoinConds(ctx context.Context, filter *searcher.Cond, cols Columns, seqNumColumn j.ColumnInteger, k DBHelpers) []j.BoolExpression {
	if filter == nil {
		return nil
	}

	var res []j.BoolExpression

	if filter.FolderIDs != nil {
		if len(filter.FolderIDs) == 0 {
			res = append(res, j.Bool(false))
		} else {
			ids := make([]j.Expression, len(filter.FolderIDs))
			for i, id := range filter.FolderIDs {
				ids[i] = k.ULID(id)
			}
			res = append(res, cols.Entries.FolderID.IN(ids...))
		}
	}

	for _, rang := range filter.NumericIDs {
		col := cols.Entries.UID
		if rang.SeqNum {
			col = seqNumColumn
		}
		if c := RangeConds(rang, col); c != nil {
			res = append(res, c)
		}
	}

	if filter.SentDateOnly {
		// Compare whole days by taking the date part of the stored value
		// verbatim, the same way the JSON text was sliced before the envelope
		// was denormalized. DATE() must not be used here: it converts to UTC,
		// so a message sent at 2007-03-26T00:00:00+03:00 would compare as
		// 2007-03-25 and land in the wrong day across every timezone boundary
		// (which is exactly what SENTSINCE/SENTBEFORE in a non-UTC zone test).
		if !filter.SentAfter.IsZero() {
			res = append(res, k.DateOnlyGtEq(k.SentDate(), filter.SentAfter))
		}
		if !filter.SentBefore.IsZero() {
			res = append(res, k.DateOnlyLt(k.SentDate(), filter.SentBefore))
		}
	} else {
		if !filter.SentAfter.IsZero() {
			res = append(res, k.InstantGt(k.SentDate(), filter.SentAfter))
		}
		if !filter.SentBefore.IsZero() {
			res = append(res, k.InstantLt(k.SentDate(), filter.SentBefore))
		}
	}

	if filter.ReceivedDateOnly {
		// Same reasoning as the sent-date branch above: RECEIVEDON/SINCE/BEFORE
		// disregard the timezone, so the calendar date must be read verbatim.
		// received_at keeps the offset the client appended with, and DATE()
		// would shift it across the day boundary in any non-UTC zone.
		if !filter.ReceivedAfter.IsZero() {
			res = append(res, k.DateOnlyGtEq(cols.ReceivedAt, filter.ReceivedAfter))
		}
		if !filter.ReceivedBefore.IsZero() {
			res = append(res, k.DateOnlyLt(cols.ReceivedAt, filter.ReceivedBefore))
		}
	} else {
		if !filter.ReceivedAfter.IsZero() {
			res = append(res, k.InstantGt(cols.ReceivedAt, filter.ReceivedAfter))
		}
		if !filter.ReceivedBefore.IsZero() {
			res = append(res, k.InstantLt(cols.ReceivedAt, filter.ReceivedBefore))
		}
	}

	if !filter.UpdatedGt.IsZero() {
		res = append(res, cols.UpdatedAt.GT(j.Int64(filter.UpdatedGt.UnixMilli())))
	}
	if !filter.UpdatedLt.IsZero() {
		res = append(res, cols.UpdatedAt.LT(j.Int64(filter.UpdatedLt.UnixMilli())))
	}
	if filter.SizeGt != 0 {
		res = append(res, cols.TotalSize.GT(j.Int(int64(filter.SizeGt))))
	}
	if filter.SizeLt != 0 {
		res = append(res, cols.TotalSize.LT(j.Int(int64(filter.SizeLt))))
	}
	if filter.ModSeqGte != 0 {
		res = append(res, k.Greatest(cols.Entries.ModSeq, cols.MsgModseq).
			GT_EQ(j.Int(int64(filter.ModSeqGte))))
	}

	if filter.Flag != nil {
		hasRecent, otherFlags := recent.FilterRecentFlag(filter.Flag)
		if len(otherFlags) > 0 {
			res = append(res, k.HasAllFlags(cols, otherFlags))
		}
		if hasRecent {
			uids := RecentUIDs(ctx)
			if len(uids) != 0 {
				res = append(res, cols.Entries.UID.IN(intValues(uids)...))
			} else {
				// No recent messages, so condition is always false.
				res = append(res, j.Bool(false))
			}
		}
	}
	if filter.NoFlag != nil {
		hasRecent, otherFlags := recent.FilterRecentFlag(filter.NoFlag)
		if len(otherFlags) > 0 {
			res = append(res, j.NOT(k.HasAnyFlag(cols, otherFlags)))
		}
		if hasRecent {
			if uids := RecentUIDs(ctx); len(uids) != 0 {
				res = append(res, cols.Entries.UID.NOT_IN(intValues(uids)...))
			}
		}
	}

	for _, not := range filter.Not {
		// XXX: NOT of a condition that does not limit anything is ignored, it
		// should match nothing instead.
		if c := AndExpression(JoinConds(ctx, not, cols, seqNumColumn, k)); c != nil {
			res = append(res, j.NOT(c))
		}
	}

	for _, or := range filter.Or {
		a, b := AndExpression(JoinConds(ctx, or[0], cols, seqNumColumn, k)),
			AndExpression(JoinConds(ctx, or[1], cols, seqNumColumn, k))
		// An operand that does not limit anything matches everything, so does
		// the OR.
		if a != nil && b != nil {
			res = append(res, a.OR(b))
		}
	}

	return res
}

// intValues renders integers for an IN (...) list. It is dialect-neutral (the
// literal constructor is shared), so it stays here rather than in a repository.
func intValues(vals []int) []j.Expression {
	res := make([]j.Expression, len(vals))
	for i, v := range vals {
		res[i] = j.Int(int64(v))
	}
	return res
}
