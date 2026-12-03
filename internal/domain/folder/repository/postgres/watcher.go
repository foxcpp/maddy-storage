package folderpostgres

import (
	"context"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	ps "github.com/go-jet/jet/v2/postgres"
)

// WatcherConfig configures the polling watcher.
type WatcherConfig struct {
	PollInterval   time.Duration
	MaxSyncEntries int
}

// Watcher is the PostgreSQL implementation of folder.Watcher.
type Watcher struct {
	cfg WatcherConfig
	db  sqlcommon.DB
}

func NewWatcher(cfg WatcherConfig, db sqlcommon.DB) *Watcher {
	return &Watcher{
		cfg: cfg,
		db:  db,
	}
}

// changedEntryRow is folder_entries plus values from joined tables.
//
// Not embedding entryRow: QRM cannot set fields of embedded unexported types.
type changedEntryRow struct {
	model.FolderEntries

	// Projected as "changed_entry_row.msg_modseq".
	MsgModSeq int64
}

func (w Watcher) Sync(ctx context.Context, folders []uuid.UUID, since folder.ModSeqState, types folder.ChangeType) ([]folder.EntryChange, error) {
	if types == folder.ChangeNone || len(folders) == 0 {
		return nil, nil
	}

	var conds []ps.BoolExpression
	if types.Includes(folder.ChangeMessageDeleted) {
		// Only report expunges for messages the client already knows about.
		// A message added and deleted after the client's snapshot is invisible;
		// sending an EXPUNGE for it would use a seqnum beyond the client's
		// known EXISTS count. Poll keeps DeletesAt >= CreatesAt so that entries
		// created and deleted between two polls fall behind the deletion cursor.
		//
		// Compare deleted_at_modseq, not entry.modseq: the latter is set at
		// creation only and does not change when the entry is deleted.
		delCond := table.FolderEntries.DeletedAtModseq.GT(ps.Int64(int64(since.DeletesAt))).
			AND(table.FolderEntries.CreatedAtModseq.LT_EQ(ps.Int64(int64(since.CreatesAt))))

		conds = append(conds, delCond)
	}
	if types.Includes(folder.ChangeNewMessage) {
		// A new entry is one created after the client's snapshot. We
		// deliberately do NOT check entry.modseq == message.modseq here:
		// if the entry was flag-updated immediately after creation its
		// modseqs diverge, but it is still a new message that the client
		// must learn about via EXISTS.
		newCond := table.FolderEntries.CreatedAtModseq.GT(ps.Int64(int64(since.CreatesAt))).
			AND(table.FolderEntries.DeletedAtModseq.IS_NULL())

		conds = append(conds, newCond)
	}
	if types.Includes(folder.ChangeMessageUpdated) {
		// Only report flag updates for entries the client already knows
		// about (created_at_modseq <= since). New entries are handled by
		// ChangeNewMessage above; including them here would cause a double
		// announcement. Message modseq is bumped on every flag change, so it is
		// compared with the UpdatesAt cursor.
		updCond := table.Messages.Modseq.GT(ps.Int64(int64(since.UpdatesAt))).
			AND(table.FolderEntries.CreatedAtModseq.LT_EQ(ps.Int64(int64(since.CreatesAt)))).
			AND(table.FolderEntries.DeletedAtModseq.IS_NULL())

		conds = append(conds, updCond)
	}
	anyChange := conds[0]
	for _, c := range conds[1:] {
		anyChange = anyChange.OR(c)
	}

	stmt := ps.SELECT(
		table.FolderEntries.AllColumns,
		table.Messages.Modseq.AS("changed_entry_row.msg_modseq"),
	).
		FROM(table.FolderEntries.
			INNER_JOIN(table.Messages, table.Messages.ID.EQ(table.FolderEntries.MessageID))).
		WHERE(table.FolderEntries.FolderID.IN(kernel.ULIDList(folders)...).AND(anyChange)).
		ORDER_BY(table.FolderEntries.FolderID, table.FolderEntries.UID).
		LIMIT(int64(w.cfg.MaxSyncEntries) + 1)

	var rows []changedEntryRow
	if err := w.db.Query(ctx, stmt, &rows); err != nil {
		return nil, err
	}

	if len(rows) == w.cfg.MaxSyncEntries+1 {
		return nil, folder.ErrSyncTooStale
	}

	models := make([]folder.EntryChange, 0, len(rows))
	for i := range rows {
		entry, err := entryAsModel(&entryRow{FolderEntries: rows[i].FolderEntries})
		if err != nil {
			return nil, err
		}

		change := folder.EntryChange{}
		if !entry.DeletedAt.IsZero() {
			change.Deleted = entry
		} else if entry.CreatedAtModSeq > since.CreatesAt {
			// Created after the client's snapshot: new for the client even if
			// the message was flag-updated since (entry and message modseqs
			// diverge in that case).
			change.New = entry
		} else {
			change.Updated = entry
		}
		change.At = folder.ModSeq(max(
			// Message or entry update or creation.
			uint64(entry.ModSeq),
			uint64(rows[i].MsgModSeq),
			// Message deletion
			uint64(entry.DeletedAtModSeq),
		))

		models = append(models, change)
	}

	if err := w.fillExpungeSeqNums(ctx, folders, since, models); err != nil {
		return nil, err
	}

	return models, nil
}

// fillExpungeSeqNums assigns SeqNum to the Deleted changes in models.
//
// SeqNum is consumed only for EXPUNGE responses (applyExpungeUpdates); the IMAP
// layer recomputes it for FETCH/STORE results and deliberately ignores it for
// new messages, because a seqnum for an entry created after the client's
// snapshot is wrong until the EXPUNGEs of the same batch are applied. Computing
// it for every changed row therefore only costs the poll a full ROW_NUMBER pass
// over the folder on the hot path, so the window below runs only when the batch
// actually contains deletions.
//
// The window is bounded by `since` the same way VisibleAt() is: without the
// CreatedAtModseq <= since bound, messages appended by concurrent sessions
// would inflate the numbering and EXPUNGEs would use a seqnum beyond the
// client's known EXISTS count ("seq too high" in imaptest runs).
func (w Watcher) fillExpungeSeqNums(ctx context.Context, folders []uuid.UUID, since folder.ModSeqState, models []folder.EntryChange) error {
	deleted := make([]*folder.Entry, 0, 8)
	for _, ch := range models {
		if ch.Deleted != nil {
			deleted = append(deleted, ch.Deleted)
		}
	}
	if len(deleted) == 0 {
		return nil
	}

	e := table.FolderEntries.AS("expunge_seqnums_entries")
	var visible ps.BoolExpression
	if since.CreatesAt != 0 {
		visible = e.CreatedAtModseq.LT_EQ(ps.Int(int64(since.CreatesAt))).
			AND(e.DeletedAtModseq.IS_NULL().OR(e.DeletedAtModseq.GT(ps.Int(int64(since.DeletesAt)))))
	} else {
		visible = e.DeletedAtModseq.IS_NULL().OR(e.DeletedAtModseq.GT(ps.Int(int64(since.DeletesAt))))
	}

	// The window must rank each deletion among ALL entries visible at `since`;
	// filtering the window input down to the deleted UIDs would renumber the
	// subset and produce wrong EXPUNGE seqnums. The UID predicate therefore sits
	// outside the window (PostgreSQL, like SQLite, cannot flatten a subquery
	// that contains a window function, so the ranks are computed before the
	// filter applies).
	//
	// The input is truncated at the highest deleted UID in each folder. The
	// window is ORDER BY uid, so rows above that point cannot affect the rank of
	// any row at or below it, and their ranks are discarded by the UID filter
	// below anyway. This makes the pass proportional to the expunged prefix
	// instead of the whole folder. It degrades to the full scan when deletions
	// reach the tail of the folder, which is the common "delete recent mail"
	// case; the win is for clients draining a backlog of old messages.
	//
	// The bound is taken per folder rather than as one global maximum. A global
	// maximum is also correct (truncating at a larger uid only includes extra
	// rows, which cannot change the rank of a row below them, and the extra
	// ranks are discarded by the UID filter below), but it would give up the
	// truncation win for every folder whose deletions sit below the largest
	// deletion elsewhere in the batch. Polls normally cover a single folder, so
	// this only matters for the multi-folder Wait path.
	maxUID := make(map[uuid.UUID]uint32, len(folders))
	for _, ent := range deleted {
		if ent.IMAPUID > maxUID[ent.FolderID] {
			maxUID[ent.FolderID] = ent.IMAPUID
		}
	}

	// Iterate folders, not maxUID, so the generated SQL is deterministic.
	var uidBound ps.BoolExpression
	for _, fld := range folders {
		bound, ok := maxUID[fld]
		if !ok {
			continue
		}

		cond := e.FolderID.EQ(kernel.ULID(fld)).AND(e.UID.LT_EQ(ps.Int(int64(bound))))
		if uidBound == nil {
			uidBound = cond
		} else {
			uidBound = uidBound.OR(cond)
		}
	}
	if uidBound == nil {
		// Sync only reports entries in `folders`, so every Deleted entry's
		// folder is in the list. Reaching this means the invariant broke, and
		// returning nil would leave SeqNum zero for a deletion, which
		// applyExpungeUpdates treats as a panic rather than an error.
		return storeerrors.LogicError{
			Text: "fillExpungeSeqNums: deleted entry in a folder that was not polled",
		}
	}

	seqnums := ps.SELECT(
		e.FolderID,
		e.UID,
		ps.ROW_NUMBER().OVER(ps.PARTITION_BY(e.FolderID).ORDER_BY(e.UID)).AS("seq"),
	).
		FROM(e).
		WHERE(e.FolderID.IN(kernel.ULIDList(folders)...).AND(visible).AND(uidBound)).
		AsTable("expunge_seqnums")

	seqFolder := e.FolderID.From(seqnums)
	seqUID := e.UID.From(seqnums)
	seq := ps.IntegerColumn("seq").From(seqnums)

	stmt := ps.SELECT(seqFolder, seqUID, seq).
		FROM(seqnums).
		WHERE(seqUID.IN(uidExpressions(deleted)...))

	var rows []struct {
		FolderID []byte `alias:"expunge_seqnums_entries.folder_id"`
		UID      int64  `alias:"expunge_seqnums_entries.uid"`
		Seq      uint32 `alias:"seq"`
	}
	if err := w.db.Query(ctx, stmt, &rows); err != nil {
		return err
	}

	type entryKey struct {
		folderID [16]byte
		uid      uint32
	}
	byKey := make(map[entryKey]uint32, len(rows))
	for _, row := range rows {
		var key entryKey
		copy(key.folderID[:], row.FolderID)
		key.uid = uint32(row.UID)
		byKey[key] = row.Seq
	}

	for _, ent := range deleted {
		ent.SeqNum = byKey[entryKey{folderID: ent.FolderID, uid: ent.IMAPUID}]
	}

	return nil
}

func uidExpressions(entries []*folder.Entry) []ps.Expression {
	out := make([]ps.Expression, 0, len(entries))
	for _, ent := range entries {
		out = append(out, ps.Int(int64(ent.IMAPUID)))
	}
	return out
}

func (w Watcher) Wait(ctx context.Context, folders []uuid.UUID, since folder.ModSeqState, types folder.ChangeType) ([]folder.EntryChange, error) {
	return folder.Poll(ctx, w, w.cfg.PollInterval, folders, since, types)
}
