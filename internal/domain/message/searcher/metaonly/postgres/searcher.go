package metaonlypostgres

import (
	"context"
	"runtime/trace"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	foldercore "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	metaonlycore "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/conv"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	j "github.com/go-jet/jet/v2/postgres"
)

type Cfg struct {
	MaxResults int
}

type Searcher struct {
	cfg Cfg

	db       sqlcommon.DB
	executor sqlcommon.Tx
}

func New(db sqlcommon.DB, cfg Cfg) *Searcher {
	return &Searcher{
		cfg:      cfg,
		db:       db,
		executor: db,
	}
}

// postgresColumns fills the dialect-neutral column struct from the generated
// tables. It is the only place in this package that names the search tables.
func postgresColumns() metaonlycore.Columns {
	return metaonlycore.Columns{
		Entries: foldercore.EntryColumns{
			FolderID:        table.FolderEntries.FolderID,
			MessageID:       table.FolderEntries.MessageID,
			UID:             table.FolderEntries.UID,
			ModSeq:          table.FolderEntries.Modseq,
			CreatedAtModSeq: table.FolderEntries.CreatedAtModseq,
			DeletedAtModSeq: table.FolderEntries.DeletedAtModseq,
		},
		EnvelopeDate:   table.Messages.EnvelopeDate,
		ReceivedAt:     table.Messages.ReceivedAt,
		UpdatedAt:      table.Messages.UpdatedAt,
		TotalSize:      table.Messages.TotalSize,
		MsgModseq:      table.Messages.Modseq,
		Flag:           table.MessageFlags.Flag,
		FlagMessageID:  table.MessageFlags.MessageID,
		EntryMessageID: table.FolderEntries.MessageID,
		FromAddr:       table.Messages.FromAddr,
		FromName:       table.Messages.FromName,
		ToAddr:         table.Messages.ToAddr,
		ToName:         table.Messages.ToName,
		CcAddr:         table.Messages.CcAddr,
	}
}

// joinConds translates the condition to the list of ANDed expressions, seq is
// the sequence number column of the query (nil if not joined).
func joinConds(ctx context.Context, filter *searcher.Cond, seq j.ColumnInteger) []j.BoolExpression {
	return metaonlycore.JoinConds(ctx, filter, postgresColumns(), seq, dbHelpers)
}

// visibleAt limits entries to the ones existing at the account state
// identified by "at" and "deletesAt" modseqs.
//
// Shared with the folder repository through foldercore, which is why no
// duplicate lives here: the two copies used to drift.
func visibleAt(e *table.FolderEntriesTable, at *folder.ModSeqState) j.BoolExpression {
	return foldercore.VisibleAt(foldercore.EntryColumns{
		FolderID:        e.FolderID,
		MessageID:       e.MessageID,
		UID:             e.UID,
		ModSeq:          e.Modseq,
		CreatedAtModSeq: e.CreatedAtModseq,
		DeletedAtModSeq: e.DeletedAtModseq,
	}, at)
}

// seqNums returns a sub-query numbering entries of each folder the way they
// were visible at the specified state. Exposed columns are "folder_id", "uid"
// and "seq". If folders is empty, all folders are numbered.
//
// The WHERE clause comes from the shared foldercore.SeqNumsWhere; this is only
// the statement shell, which must stay per-dialect because AS/AsTable yield the
// dialect's ReadableTable/SelectTable types.
func seqNums(at *folder.ModSeqState, folders []uuid.UUID, maxUID uint32) (sub j.SelectTable, folderID j.ColumnBytea, uid, seq j.ColumnInteger) {
	e := table.FolderEntries.AS("seqnums_entries")

	sub = j.SELECT(
		e.FolderID,
		e.UID,
		j.ROW_NUMBER().OVER(j.PARTITION_BY(e.FolderID).ORDER_BY(e.UID)).AS("seq"),
	).
		FROM(e).
		WHERE(foldercore.SeqNumsWhere(foldercore.EntryColumns{
			FolderID:        e.FolderID,
			MessageID:       e.MessageID,
			UID:             e.UID,
			ModSeq:          e.Modseq,
			CreatedAtModSeq: e.CreatedAtModseq,
			DeletedAtModSeq: e.DeletedAtModseq,
		}, folders, at, maxUID, dbHelpersImpl{})).
		AsTable("seqnums")

	return sub, e.FolderID.From(sub), e.UID.From(sub), j.IntegerColumn("seq").From(sub)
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
		where: table.Folders.AccountID.EQ(postgres.UUID(accountID)),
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
		sub, subFolder, subUID, subSeq := seqNums(opts.At, cond.FolderIDs, metaonlycore.CondMaxUID(cond))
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
		dbHelpers.Greatest(e.Modseq, table.Messages.Modseq).AS("boundary_row.mod_seq"),
	).
		FROM(q.from).
		WHERE(q.where.AND(e.UID.IN(postgres.IntValues(uids)...)))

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
	q := newQuery(ctx, accountID, cond, opts, metaonlycore.AggregateNeedsMessages(cond, opts))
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
		proj = append(proj, dbHelpers.Greatest(j.MAX(e.Modseq), j.MAX(table.Messages.Modseq)).AS(alias+"max_mod_seq"))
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
		var found metaonlycore.AggregatedRow
		if err := s.executor.Query(ctx, stmt, &found); err != nil {
			return searcher.SearchResult{}, err
		}
		res := found.AsModel()
		if err := s.resolveBoundaryModSeqs(ctx, accountID, cond, cond.FolderIDs, opts, &res); err != nil {
			return searcher.SearchResult{}, err
		}
		return res, nil
	}

	var found []metaonlycore.AggregatedRow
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
		d := found[i].AsModel()
		id, err := conv.UUIDFromBlob(found[i].FolderID)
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
	defer trace.StartRegion(ctx, "maddy-storage/message.searcher.metaonly.postgres.Search").End()

	const alias = "found_row."

	e := table.FolderEntries
	q := newQuery(ctx, accountID, cond, opts, true)

	// We don't bother using DB to aggregate results as we will have all of them
	// in memory anyway.
	proj := []j.Projection{
		e.FolderID.AS(alias + "folder_id"),
		e.MessageID.AS(alias + "message_id"),
		e.UID.AS(alias + "uid"),
		dbHelpers.Greatest(e.Modseq, table.Messages.Modseq).AS(alias + "modseq"),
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
		ORDER_BY(metaonlycore.OrderClauses(opts.Sort, postgresColumns())...)
	if s.cfg.MaxResults != 0 {
		stmt = stmt.LIMIT(int64(s.cfg.MaxResults))
	}

	var rows []metaonlycore.FoundRow
	if err := s.executor.Query(ctx, stmt, &rows); err != nil {
		return searcher.SearchResult{}, err
	}

	res := searcher.SearchResult{
		All: make([]searcher.FoundMsg, 0, len(rows)),
	}
	for i := range rows {
		m, err := rows[i].AsModel()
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
