package foldersqlite

import (
	"context"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/oklog/ulid/v2"
)

type WatcherConfig struct {
	PollInterval   time.Duration
	MaxSyncEntries int
}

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

	// Projected as "changed_entry_row.seq" and "changed_entry_row.msg_modseq".
	Seq       uint32
	MsgModSeq int64
}

func (w Watcher) Sync(ctx context.Context, folders []ulid.ULID, since folder.ModSeqState, types folder.ChangeType) ([]folder.EntryChange, error) {
	if types == folder.ChangeNone || len(folders) == 0 {
		return nil, nil
	}

	// seqnums computes sequence numbers relative to the client's snapshot at
	// `since`. The CreatedAtModseq <= since bound matches visibleAt(): without
	// it, messages appended by concurrent sessions (created_at_modseq > since)
	// inflate the ROW_NUMBER window, making seqnums for expunge/update FETCH
	// responses exceed the client's known EXISTS count ("seq too high" in imaptest run).
	// This bounded CTE is used for Deleted and Updated entries.
	// When since==0 there is no prior snapshot, so we use the unbounded window.
	seqNumEntries := table.FolderEntries.AS("seqnums_entries")
	var boundedWhere j.BoolExpression
	if since.CreatesAt != 0 {
		boundedWhere = seqNumEntries.CreatedAtModseq.LT_EQ(j.Int(int64(since.CreatesAt))).
			AND(seqNumEntries.DeletedAtModseq.IS_NULL().OR(seqNumEntries.DeletedAtModseq.GT(j.Int(int64(since.DeletesAt)))))
	} else {
		boundedWhere = seqNumEntries.DeletedAtModseq.IS_NULL().OR(seqNumEntries.DeletedAtModseq.GT(j.Int(int64(since.DeletesAt))))
	}

	// Both windows are scoped to `folders` with FolderID.IN. ROW_NUMBER is
	// already PARTITION BY folder_id and the outer query only reads these
	// folders, so the results are identical. Without the predicate SQLite
	// materializes every folder_entries row in the database (all folders,
	// twice) on every poll, which dominated APPEND latency (~0.6s of a 1s
	// APPEND with 261k entries).
	seqnums := j.SELECT(
		seqNumEntries.FolderID,
		seqNumEntries.UID,
		j.ROW_NUMBER().OVER(j.PARTITION_BY(seqNumEntries.FolderID).ORDER_BY(seqNumEntries.UID)).AS("seq"),
	).
		FROM(seqNumEntries).
		WHERE(seqNumEntries.FolderID.IN(sqlite.ULIDList(folders)...).AND(boundedWhere)).
		AsTable("seqnums")
	seqFolder := seqNumEntries.FolderID.From(seqnums)
	seqUID := seqNumEntries.UID.From(seqnums)
	seq := j.IntegerColumn("seq").From(seqnums)

	// newSeqnums is the unbounded window used to assign seqnums to newly
	// arrived messages. New messages have created_at_modseq > since so they
	// are absent from the bounded CTE above. Their final seqnum is their
	// position in the full current view (after all concurrent additions are
	// accounted for), which is what the client will see once EXISTS is sent.
	newEntries := table.FolderEntries.AS("new_seqnums_entries")
	newSeqnums := j.SELECT(
		newEntries.FolderID,
		newEntries.UID,
		j.ROW_NUMBER().OVER(j.PARTITION_BY(newEntries.FolderID).ORDER_BY(newEntries.UID)).AS("seq"),
	).
		FROM(newEntries).
		WHERE(newEntries.FolderID.IN(sqlite.ULIDList(folders)...).
			AND(newEntries.DeletedAtModseq.IS_NULL().OR(newEntries.DeletedAtModseq.GT(j.Int(int64(since.DeletesAt)))))).
		AsTable("new_seqnums")
	newSeqFolder := newEntries.FolderID.From(newSeqnums)
	newSeqUID := newEntries.UID.From(newSeqnums)
	newSeq := j.IntegerColumn("seq").From(newSeqnums)

	var conds []j.BoolExpression
	if types.Includes(folder.ChangeMessageDeleted) {
		// Only report expunges for messages the client already knows about.
		// A message added and deleted after the client's snapshot is invisible;
		// sending an EXPUNGE for it would use a seqnum beyond the client's
		// known EXISTS count. Poll keeps DeletesAt >= CreatesAt so that entries
		// created and deleted between two polls fall behind the deletion cursor.
		//
		// Compare deleted_at_modseq, not entry.modseq: the latter is set at
		// creation only and does not change when the entry is deleted.
		delCond := table.FolderEntries.DeletedAtModseq.GT(j.Int64(int64(since.DeletesAt))).
			AND(table.FolderEntries.CreatedAtModseq.LT_EQ(j.Int64(int64(since.CreatesAt))))

		conds = append(conds, delCond)
	}
	if types.Includes(folder.ChangeNewMessage) {
		// A new entry is one created after the client's snapshot. We
		// deliberately do NOT check entry.modseq == message.modseq here:
		// if the entry was flag-updated immediately after creation its
		// modseqs diverge, but it is still a new message that the client
		// must learn about via EXISTS.
		newCond := table.FolderEntries.CreatedAtModseq.GT(j.Int64(int64(since.CreatesAt))).
			AND(table.FolderEntries.DeletedAtModseq.IS_NULL())

		conds = append(conds, newCond)
	}
	if types.Includes(folder.ChangeMessageUpdated) {
		// Only report flag updates for entries the client already knows
		// about (created_at_modseq <= since). New entries are handled by
		// ChangeNewMessage above; including them here would cause a double
		// announcement. Message modseq is bumped on every flag change, so it is
		// compared with the UpdatesAt cursor.
		updCond := table.Messages.Modseq.GT(j.Int64(int64(since.UpdatesAt))).
			AND(table.FolderEntries.CreatedAtModseq.LT_EQ(j.Int64(int64(since.CreatesAt)))).
			AND(table.FolderEntries.DeletedAtModseq.IS_NULL())

		conds = append(conds, updCond)
	}
	anyChange := conds[0]
	for _, c := range conds[1:] {
		anyChange = anyChange.OR(c)
	}

	stmt := j.SELECT(
		table.FolderEntries.AllColumns,
		table.Messages.Modseq.AS("changed_entry_row.msg_modseq"),
		// Use bounded seqnums for deleted/updated; unbounded for new (bounded will be NULL).
		j.COALESCE(seq, newSeq).AS("changed_entry_row.seq"),
	).
		FROM(table.FolderEntries.
			INNER_JOIN(table.Messages, table.Messages.ID.EQ(table.FolderEntries.MessageID)).
			LEFT_JOIN(seqnums, seqUID.EQ(table.FolderEntries.UID).AND(seqFolder.EQ(table.FolderEntries.FolderID))).
			LEFT_JOIN(newSeqnums, newSeqUID.EQ(table.FolderEntries.UID).AND(newSeqFolder.EQ(table.FolderEntries.FolderID)))).
		WHERE(table.FolderEntries.FolderID.IN(sqlite.ULIDList(folders)...).AND(anyChange)).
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
		entry, err := entryAsModel(&entryRow{FolderEntries: rows[i].FolderEntries, Seq: rows[i].Seq})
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
	return models, nil
}

func (w Watcher) Wait(ctx context.Context, folders []ulid.ULID, since folder.ModSeqState, types folder.ChangeType) ([]folder.EntryChange, error) {
	return folder.Poll(ctx, w, w.cfg.PollInterval, folders, since, types)
}
