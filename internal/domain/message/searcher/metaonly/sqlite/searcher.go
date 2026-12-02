package searchersqlite

import (
	"context"
	"runtime/trace"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
)

type Cfg struct {
	MaxResults int
}

type Searcher struct {
	cfg Cfg

	db       sqlcommon.DB
	executor sqlcommon.Tx
}

var (
	// sentDate is the parsed envelope date, falling back to received_at when the
	// envelope carried no usable date.
	//
	// The envelope_date column stores a zero date verbatim (the sent-date sort
	// needs to order it first, exactly as the JSON text did), so filters must
	// explicitly discard it here. Binding the sentinel as a parameter keeps the
	// comparison in jet's timestamp representation instead of relying on how
	// SQLite happens to render year 1.
	sentDate = j.TimestampExp(j.COALESCE(
		j.NULLIF(table.Messages.EnvelopeDate, zeroTimestamp),
		table.Messages.ReceivedAt,
	))
)

// zeroTimestamp is time.Time{} as written by the repository, used to recognise
// an unparsed envelope date.
var zeroTimestamp = func() j.TimestampExpression {
	return sqlite.Timestamp(time.Time{})
}()

func New(db sqlcommon.DB, cfg Cfg) *Searcher {
	return &Searcher{
		cfg:      cfg,
		db:       db,
		executor: db,
	}
}

// andExpression joins conditions, returns nil if there are none.
func andExpression(conds []j.BoolExpression) j.BoolExpression {
	if len(conds) == 0 {
		return nil
	}

	res := conds[0]
	for _, c := range conds[1:] {
		res = res.AND(c)
	}
	return res
}

// visibleAt limits entries to the ones existing at the account state
// identified by "at" and "deletesAt" modseqs.
func visibleAt(e *table.FolderEntriesTable, at *folder.ModSeqState) j.BoolExpression {
	// XXX: Duplicated in folder repository code.

	if at == nil {
		return j.Bool(true)
	}

	deletesAt := at.DeletesAt
	if deletesAt == 0 {
		deletesAt = at.CreatesAt
	}

	return e.CreatedAtModseq.LT_EQ(j.Int(int64(at.CreatesAt))).
		AND(e.DeletedAtModseq.IS_NULL().OR(e.DeletedAtModseq.GT(j.Int(int64(deletesAt)))))
}

// seqNums returns a sub-query numbering entries of each folder the way they
// were visible at the specified state. Exposed columns are "folder_id", "uid"
// and "seq". If folders is empty, all folders are numbered.
//
// maxUID, when non-zero, stops the numbering at that UID. Sequence numbers are
// positional (the count of visible entries with a lower UID), so entries above
// the highest UID the query can match cannot affect any sequence number the
// caller receives. Bounding the window this way keeps a fetch of a handful of
// entries from numbering the whole folder.
func seqNums(at *folder.ModSeqState, folders []uuid.UUID, maxUID uint32) (sub j.SelectTable, folderID j.ColumnBlob, uid, seq j.ColumnInteger) {
	// XXX: Duplicated in folder repository code.
	if at == nil {
		panic("ranges.At must be set to use ranges.SeqNum or returnSeq")
	}

	e := table.FolderEntries.AS("seqnums_entries")

	where := visibleAt(e, at)
	if len(folders) != 0 {
		where = e.FolderID.IN(sqlite.ULIDList(folders)...).AND(where)
	}
	if maxUID != 0 {
		where = where.AND(e.UID.LT_EQ(j.Int(int64(maxUID))))
	}

	sub = j.SELECT(
		e.FolderID,
		e.UID,
		j.ROW_NUMBER().OVER(j.PARTITION_BY(e.FolderID).ORDER_BY(e.UID)).AS("seq"),
	).
		FROM(e).
		WHERE(where).
		AsTable("seqnums")

	return sub, e.FolderID.From(sub), e.UID.From(sub), j.IntegerColumn("seq").From(sub)
}

// condMaxUID returns the highest UID the condition can match, or 0 when it does
// not limit UIDs. Ranges expressed in sequence numbers are ignored: their
// values are positions, not UIDs, and using them as a UID bound would drop rows.
func condMaxUID(cond *searcher.Cond) uint32 {
	var res uint32
	for _, rang := range cond.NumericIDs {
		if rangMaxUID := rang.MaxUID(); res == 0 || rangMaxUID > res {
			res = rangMaxUID
		}
	}
	return res
}

// rangeConds returns nil if the range does not limit anything.
func rangeConds(rang folder.Range, seq j.ColumnInteger) j.BoolExpression {
	col := table.FolderEntries.UID
	if rang.SeqNum {
		col = seq
	}

	var conds []j.BoolExpression
	if len(rang.Values) != 0 {
		conds = append(conds, col.IN(sqlite.IntValues(rang.Values)...))
	}
	for _, inter := range rang.Intervals {
		conds = append(conds, col.BETWEEN(j.Int(int64(inter.Since)), j.Int(int64(inter.Until))))
	}

	switch {
	case len(conds) == 0 && rang.Values != nil:
		// Explicitly empty set matches nothing. Do not rely on "IN (NULL)"
		// here as it is NULL (not false) and so survives no negation.
		return j.Bool(false)
	case len(conds) == 0:
		return nil
	}

	cond := conds[0]
	for _, c := range conds[1:] {
		cond = cond.OR(c)
	}
	return cond
}

func flagsInCond(flags []string) j.BoolExpression {
	lower := make([]j.Expression, len(flags))
	for i, f := range flags {
		lower[i] = j.String(strings.ToLower(f))
	}
	return j.LOWER(table.MessageFlags.Flag).IN(lower...)
}

// hasAllFlags matches entries whose message carries every one of flags.
//
// The subquery is correlated on folder_entries.message_id rather than
// messages.id: the column values are equal for any row that survives the
// messages join, but using the folder_entries column keeps the subquery
// answerable when messages is not joined at all.
func hasAllFlags(flags []string) j.BoolExpression {
	return j.EXISTS(
		j.SELECT(j.Int(1)).
			FROM(table.MessageFlags).
			WHERE(table.MessageFlags.MessageID.EQ(table.FolderEntries.MessageID).
				AND(flagsInCond(flags))).
			GROUP_BY(table.MessageFlags.MessageID).
			HAVING(j.COUNT(j.STAR).EQ(j.Int(int64(len(flags))))),
	)
}

func hasAnyFlag(flags []string) j.BoolExpression {
	return j.EXISTS(
		j.SELECT(j.Int(1)).
			FROM(table.MessageFlags).
			WHERE(table.MessageFlags.MessageID.EQ(table.FolderEntries.MessageID).
				AND(flagsInCond(flags))),
	)
}

// joinConds translates the condition to the list of ANDed expressions, seq is the
// sequence number column of the query (nil if not joined).
func joinConds(ctx context.Context, filter *searcher.Cond, seqNumColumn j.ColumnInteger) []j.BoolExpression {
	if filter == nil {
		return nil
	}

	var res []j.BoolExpression

	if filter.FolderIDs != nil {
		if len(filter.FolderIDs) == 0 {
			res = append(res, j.Bool(false))
		} else {
			res = append(res, table.FolderEntries.FolderID.IN(sqlite.ULIDList(filter.FolderIDs)...))
		}
	}

	for _, rang := range filter.NumericIDs {
		if c := rangeConds(rang, seqNumColumn); c != nil {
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
			res = append(res,
				j.StringExp(j.Func("substr", sentDate, j.Int(1), j.Int(10))).
					GT_EQ(j.StringExp(j.Func("substr", sqlite.Timestamp(filter.SentAfter), j.Int(1), j.Int(10)))),
			)
		}
		if !filter.SentBefore.IsZero() {
			res = append(res,
				j.StringExp(j.Func("substr", sentDate, j.Int(1), j.Int(10))).
					LT(j.StringExp(j.Func("substr", sqlite.Timestamp(filter.SentBefore), j.Int(1), j.Int(10)))),
			)
		}
	} else {
		if !filter.SentAfter.IsZero() {
			res = append(res,
				j.IntExp(j.Func("unixepoch", sentDate)).
					GT(j.IntExp(j.Func("unixepoch", sqlite.Timestamp(filter.SentAfter)))),
			)
		}
		if !filter.SentBefore.IsZero() {
			res = append(res,
				j.IntExp(j.Func("unixepoch", sentDate)).
					LT(j.IntExp(j.Func("unixepoch", sqlite.Timestamp(filter.SentBefore)))),
			)
		}
	}

	if filter.ReceivedDateOnly {
		// Same reasoning as the sent-date branch above: RECEIVEDON/SINCE/BEFORE
		// disregard the timezone, so the calendar date must be read verbatim.
		// received_at keeps the offset the client appended with, and DATE()
		// would shift it across the day boundary in any non-UTC zone.
		if !filter.ReceivedAfter.IsZero() {
			res = append(res,
				j.StringExp(j.Func("substr", table.Messages.ReceivedAt, j.Int(1), j.Int(10))).
					GT_EQ(j.StringExp(j.Func("substr", sqlite.Timestamp(filter.ReceivedAfter), j.Int(1), j.Int(10)))),
			)
		}
		if !filter.ReceivedBefore.IsZero() {
			res = append(res,
				j.StringExp(j.Func("substr", table.Messages.ReceivedAt, j.Int(1), j.Int(10))).
					LT(j.StringExp(j.Func("substr", sqlite.Timestamp(filter.ReceivedBefore), j.Int(1), j.Int(10)))),
			)
		}
	} else {
		if !filter.ReceivedAfter.IsZero() {
			res = append(res, table.Messages.ReceivedAt.GT(sqlite.Timestamp(filter.ReceivedAfter)))
		}
		if !filter.ReceivedBefore.IsZero() {
			res = append(res, table.Messages.ReceivedAt.LT(sqlite.Timestamp(filter.ReceivedBefore)))
		}
	}

	if !filter.UpdatedGt.IsZero() {
		res = append(res, table.Messages.UpdatedAt.GT(j.Int64(filter.UpdatedGt.UnixMilli())))
	}
	if !filter.UpdatedLt.IsZero() {
		res = append(res, table.Messages.UpdatedAt.LT(j.Int64(filter.UpdatedLt.UnixMilli())))
	}
	if filter.SizeGt != 0 {
		res = append(res, table.Messages.TotalSize.GT(j.Int(int64(filter.SizeGt))))
	}
	if filter.SizeLt != 0 {
		res = append(res, table.Messages.TotalSize.LT(j.Int(int64(filter.SizeLt))))
	}
	if filter.ModSeqGte != 0 {
		res = append(res, j.IntExp(j.Func("max", table.FolderEntries.Modseq, table.Messages.Modseq)).
			GT_EQ(j.Int(int64(filter.ModSeqGte))))
	}

	if filter.Flag != nil {
		hasRecent, otherFlags := recent.FilterRecentFlag(filter.Flag)
		if len(otherFlags) > 0 {
			res = append(res, hasAllFlags(otherFlags))
		}
		if hasRecent {
			uids := recentUIDs(ctx)
			if len(uids) != 0 {
				res = append(res, table.FolderEntries.UID.IN(sqlite.IntValues(uids)...))
			} else {
				// No recent messages, so condition is always false.
				res = append(res, j.Bool(false))
			}
		}
	}
	if filter.NoFlag != nil {
		hasRecent, otherFlags := recent.FilterRecentFlag(filter.NoFlag)
		if len(otherFlags) > 0 {
			res = append(res, j.NOT(hasAnyFlag(otherFlags)))
		}
		if hasRecent {
			if uids := recentUIDs(ctx); len(uids) != 0 {
				res = append(res, table.FolderEntries.UID.NOT_IN(sqlite.IntValues(uids)...))
			}
		}
	}

	for _, not := range filter.Not {
		// XXX: NOT of a condition that does not limit anything is ignored, it
		// should match nothing instead.
		if c := andExpression(joinConds(ctx, not, seqNumColumn)); c != nil {
			res = append(res, j.NOT(c))
		}
	}

	for _, or := range filter.Or {
		a, b := andExpression(joinConds(ctx, or[0], seqNumColumn)), andExpression(joinConds(ctx, or[1], seqNumColumn))
		// An operand that does not limit anything matches everything, so does
		// the OR.
		if a != nil && b != nil {
			res = append(res, a.OR(b))
		}
	}

	return res
}

func recentUIDs(ctx context.Context) []int {
	set, ok := recent.SetFromContext(ctx)
	if !ok || set.Empty() {
		return nil
	}
	return set.AsIMAPUIDList()
}

// aggregateNeedsMessages reports whether the aggregated query reads any
// messages column in its projections.
func aggregateNeedsMessages(cond *searcher.Cond, opts searcher.Opts) bool {
	if opts.ReturnModSeq || opts.ReturnTotalSize {
		return true
	}
	return condNeedsMessages(cond)
}

// condNeedsMessages reports whether evaluating the condition reads a messages
// column. Flag subqueries are correlated on folder_entries.message_id, which
// is a folder_entries column, so they do not count.
func condNeedsMessages(cond *searcher.Cond) bool {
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

	if slices.ContainsFunc(cond.Not, condNeedsMessages) {
		return true
	}
	for _, or := range cond.Or {
		if slices.ContainsFunc(or, condNeedsMessages) {
			return true
		}
	}

	return false
}

// query is the part shared by all searches: entries joined with their messages
// and folders, limited to the account and visible at the requested state.
//
// The messages join is optional: it is only needed when the query reads a
// messages column. Aggregates that do not (e.g. COUNT(uid), MAX(uid)) skip it
// and rely on the foreign key instead, which is a large win because messages
// rows are ~1.7 KB each while the needed columns are covered by an index.
type query struct {
	from  j.ReadableTable
	where j.BoolExpression
	seq   j.ColumnInteger // nil unless sequence numbers are joined
}

func newQuery(ctx context.Context, accountID uuid.UUID, cond *searcher.Cond, opts searcher.Opts, needMessages bool) query {
	e := table.FolderEntries

	q := query{
		where: table.Folders.AccountID.EQ(sqlite.ULID(accountID)),
	}
	if needMessages {
		q.from = e.
			INNER_JOIN(table.Messages, table.Messages.ID.EQ(e.MessageID)).
			INNER_JOIN(table.Folders, table.Folders.ID.EQ(e.FolderID))
	} else {
		q.from = e.INNER_JOIN(table.Folders, table.Folders.ID.EQ(e.FolderID))
		// The messages join used to drop entries whose message is gone. The
		// foreign key is ON DELETE SET NULL, so message_id is NULL for them
		// and the same rows are excluded without reading messages.
		q.where = q.where.AND(e.MessageID.IS_NOT_NULL())
	}

	switch {
	case cond.NeedsSeqNum() || opts.ReturnSeqNums:
		sub, subFolder, subUID, subSeq := seqNums(opts.At, cond.FolderIDs, condMaxUID(cond))
		q.from = q.from.INNER_JOIN(sub, subUID.EQ(e.UID).AND(subFolder.EQ(e.FolderID)))
		q.seq = subSeq
	case opts.At != nil:
		q.where = q.where.AND(visibleAt(e, opts.At))
	default:
		q.where = q.where.AND(e.DeletedAtModseq.IS_NULL())
	}

	for _, c := range joinConds(ctx, cond, q.seq) {
		q.where = q.where.AND(c)
	}

	return q
}

func (s *Searcher) Search(ctx context.Context, accountID uuid.UUID, cond *searcher.Cond, opts searcher.Opts) (searcher.SearchResult, error) {
	var (
		res searcher.SearchResult
		err error
	)
	if opts.ReturnAll {
		res, err = s.searchAll(ctx, accountID, cond, opts)
	} else {
		res, err = s.searchAggregated(ctx, accountID, cond, opts)
	}
	if err != nil {
		return searcher.SearchResult{}, storeerrors.InternalError{Reason: err}
	}

	return res, nil
}

// boundaryRow is a single row of the boundary-modseq lookup. It needs a named
// type: jet maps result columns onto struct fields and ignores an anonymous one.
type boundaryRow struct {
	UID    uint32
	ModSeq int64
}

// resolveBoundaryModSeqs fills in MinModSeq and MaxModSeqOfBound, the modseqs
// of the messages sitting on the MIN and MAX boundaries.
//
// The aggregate statement cannot project them: max(a, b) is a scalar function
// so FILTER rejects it, and referring to MIN(uid) inside a FILTER condition is
// reported as aggregate misuse. Since the boundary UIDs are already known, one
// small query over just those two UIDs is both simpler and cheaper than
// restructuring the aggregate into two passes.
//
// Grouped results are resolved through this same helper once per folder, so
// the boundary modseq always travels with the row that owns the boundary.
func (s *Searcher) resolveBoundaryModSeqs(
	ctx context.Context, accountID uuid.UUID, cond *searcher.Cond, folderScope []uuid.UUID,
	opts searcher.Opts, res *searcher.SearchResult,
) error {
	if !opts.ReturnModSeq {
		return nil
	}

	uids := make([]uint32, 0, 2)
	maxUID := uint32(0)
	if opts.ReturnMinUID && res.MinUID != 0 {
		uids = append(uids, res.MinUID)
	}
	if opts.ReturnMaxUID && res.MaxUID != 0 {
		uids = append(uids, res.MaxUID)
		maxUID = res.MaxUID
	}
	if len(uids) == 0 {
		return nil
	}

	e := table.FolderEntries
	// Reuse the caller's filters, but restrict the lookup to the mailbox whose
	// boundaries are being resolved: the same UID can exist in several
	// mailboxes, and only the matching entry carries the right modseq.
	scopeCond := *cond
	scopeCond.FolderIDs = folderScope
	q := newQuery(ctx, accountID, &scopeCond, opts, true)
	stmt := j.SELECT(
		e.UID.AS("boundary_row.uid"),
		j.Func("max", e.Modseq, table.Messages.Modseq).AS("boundary_row.mod_seq"),
	).
		FROM(q.from).
		WHERE(q.where.AND(e.UID.IN(sqlite.IntValues(uids)...)))

	var rows []boundaryRow
	if err := s.executor.Query(ctx, stmt, &rows); err != nil {
		return err
	}

	for _, row := range rows {
		if opts.ReturnMinUID && row.UID == res.MinUID {
			res.MinModSeq = folder.ModSeq(row.ModSeq)
		}
		if opts.ReturnMaxUID && row.UID == maxUID {
			res.MaxModSeqOfBound = folder.ModSeq(row.ModSeq)
		}
	}
	return nil
}

func (s *Searcher) searchAggregated(ctx context.Context, accountID uuid.UUID, cond *searcher.Cond, opts searcher.Opts) (searcher.SearchResult, error) {
	const alias = "aggregated_row."

	e := table.FolderEntries

	var proj []j.Projection
	if opts.GroupByFolder {
		proj = append(proj, e.FolderID.AS(alias+"folder_id"))
	}
	q := newQuery(ctx, accountID, cond, opts, aggregateNeedsMessages(cond, opts))
	if opts.ReturnMinUID {
		proj = append(proj, j.MIN(e.UID).AS(alias+"min_uid"))
		if opts.ReturnSeqNums {
			proj = append(proj, j.MIN(q.seq).AS(alias+"min_seq"))
		}
	}
	if opts.ReturnMaxUID {
		proj = append(proj, j.MAX(e.UID).AS(alias+"max_uid"))
		if opts.ReturnSeqNums {
			proj = append(proj, j.MAX(q.seq).AS(alias+"max_seq"))
		}
	}
	if opts.ReturnCount {
		proj = append(proj, j.COUNT(e.UID).AS(alias+"count"))
	}
	if opts.ReturnModSeq {
		proj = append(proj, j.Func("max", j.MAX(e.Modseq), j.MAX(table.Messages.Modseq)).AS(alias+"max_mod_seq"))
	}
	if opts.ReturnTotalSize {
		proj = append(proj, j.SUM(table.Messages.TotalSize).AS(alias+"total_size"))
	}

	if len(proj) == 0 {
		return searcher.SearchResult{}, nil
	}

	stmt := j.SELECT(proj[0], proj[1:]...).
		FROM(q.from).
		WHERE(q.where)

	if !opts.GroupByFolder {
		var found aggregatedRow
		if err := s.executor.Query(ctx, stmt, &found); err != nil {
			return searcher.SearchResult{}, err
		}
		res := found.asModel()
		if err := s.resolveBoundaryModSeqs(ctx, accountID, cond, cond.FolderIDs, opts, &res); err != nil {
			return searcher.SearchResult{}, err
		}
		return res, nil
	}

	var found []aggregatedRow
	if err := s.executor.Query(ctx, stmt.GROUP_BY(e.FolderID), &found); err != nil {
		return searcher.SearchResult{}, err
	}

	res := searcher.SearchResult{
		ByFolder: make(map[uuid.UUID]*searcher.SearchResult, len(cond.FolderIDs)),
	}
	// GROUP BY does not return rows for folders without matches, but callers
	// expect a (zero) result for each requested folder.
	for _, id := range cond.FolderIDs {
		res.ByFolder[id] = &searcher.SearchResult{}
	}

	// Zero means "unset" for min values, so it must not win the comparison.
	minNonZero := func(a, b uint32) uint32 {
		if a == 0 {
			return b
		}
		if b == 0 {
			return a
		}
		return min(a, b)
	}

	for i := range found {
		d := found[i].asModel()
		id, err := sqlite.UUIDFromBlob(found[i].FolderID)
		if err != nil {
			return searcher.SearchResult{}, err
		}

		res.MinUID = minNonZero(res.MinUID, d.MinUID)
		res.MaxUID = max(res.MaxUID, d.MaxUID)
		res.MinSeq = minNonZero(res.MinSeq, d.MinSeq)
		res.MaxSeq = max(res.MaxSeq, d.MaxSeq)
		res.Count += d.Count
		res.MaxModSeq = max(res.MaxModSeq, d.MaxModSeq)
		res.TotalSize += d.TotalSize

		res.ByFolder[id] = &d
	}

	// Each per-folder row owns its own boundaries, so the modseqs are resolved
	// against that folder alone. The global values are then taken from the row
	// that actually won the overall minimum/maximum UID, keeping the modseq
	// attached to the message it describes.
	for id, sub := range res.ByFolder {
		if err := s.resolveBoundaryModSeqs(ctx, accountID, cond, []uuid.UUID{id}, opts, sub); err != nil {
			return searcher.SearchResult{}, err
		}
		if sub.MinUID != 0 && sub.MinUID == res.MinUID {
			res.MinModSeq = sub.MinModSeq
		}
		if sub.MaxUID != 0 && sub.MaxUID == res.MaxUID {
			res.MaxModSeqOfBound = sub.MaxModSeqOfBound
		}
	}

	return res, nil
}

func (s *Searcher) searchAll(ctx context.Context, accountID uuid.UUID, cond *searcher.Cond, opts searcher.Opts) (searcher.SearchResult, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.searcher.metaonly.sqlite.Search").End()

	const alias = "found_row."

	e := table.FolderEntries
	q := newQuery(ctx, accountID, cond, opts, true)

	// We don't bother using DB to aggregate results as we will have all of them
	// in memory anyway.
	proj := []j.Projection{
		e.FolderID.AS(alias + "folder_id"),
		e.MessageID.AS(alias + "message_id"),
		e.UID.AS(alias + "uid"),
		j.Func("max", e.Modseq, table.Messages.Modseq).AS(alias + "modseq"),
		table.Messages.UpdatedAt.AS(alias + "updated_at"),
		table.Messages.TotalSize.AS(alias + "total_size"),
		e.DeletedAtModseq.AS(alias + "deleted_at"),
	}
	if opts.ReturnSeqNums {
		proj = append(proj, q.seq.AS(alias+"seq"))
	}

	stmt := j.SELECT(proj[0], proj[1:]...).
		FROM(q.from).
		WHERE(q.where).
		ORDER_BY(orderClauses(opts.Sort)...)
	if s.cfg.MaxResults != 0 {
		stmt = stmt.LIMIT(int64(s.cfg.MaxResults))
	}

	var rows []foundRow
	if err := s.executor.Query(ctx, stmt, &rows); err != nil {
		return searcher.SearchResult{}, err
	}

	res := searcher.SearchResult{
		All: make([]searcher.FoundMsg, 0, len(rows)),
	}
	for i := range rows {
		m, err := rows[i].asModel()
		if err != nil {
			return searcher.SearchResult{}, err
		}
		res.Add(&opts, m)
	}

	return res, nil
}

func (s *Searcher) SearchFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts searcher.Opts) (searcher.SearchResult, error) {
	return s.Search(ctx, accountID, &searcher.Cond{
		FolderIDs: []uuid.UUID{folderID},
		Flag:      []string{flag},
	}, opts)
}

func (s *Searcher) SearchWithoutFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts searcher.Opts) (searcher.SearchResult, error) {
	return s.Search(ctx, accountID, &searcher.Cond{
		FolderIDs: []uuid.UUID{folderID},
		NoFlag:    []string{flag},
	}, opts)
}

func (s *Searcher) SearchFolder(ctx context.Context, accountID, folderID uuid.UUID, opts searcher.Opts) (searcher.SearchResult, error) {
	return s.Search(ctx, accountID, &searcher.Cond{
		FolderIDs: []uuid.UUID{folderID},
	}, opts)
}

func (s *Searcher) Tx(ctx context.Context, inTx func(ctx context.Context, s searcher.Searcher) error) error {
	if s.db == nil {
		contextlib.Logger(ctx).Debug("nested transactions not supported, reusing outer transaction")
		return inTx(ctx, s)
	}

	return s.db.Tx(ctx, true, func(tx sqlcommon.Tx) error {
		return inTx(ctx, &Searcher{
			cfg:      s.cfg,
			executor: tx,
		})
	})
}
