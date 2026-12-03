package messagepostgres

import (
	"context"
	"fmt"
	"runtime/trace"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	foldercore "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messagecore "github.com/foxcpp/maddy-storage/internal/domain/message/repository/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	ps "github.com/go-jet/jet/v2/postgres"
)

type repo struct {
	db       *postgres.DB
	executor sqlcommon.Tx
}

func New(db postgres.DB) message.Repo {
	return repo{db: &db, executor: db}
}

func NewTx(tx sqlcommon.Tx) message.Repo {
	return repo{executor: tx}
}

var _ message.Repo = repo{}

func (r repo) inTx(ctx context.Context, fn func(r repo) error) error {
	if r.db == nil {
		contextlib.Logger(ctx).Debug("nested transactions not supported, reusing outer transaction")
		return fn(r)
	}

	return r.db.Tx(ctx, false, func(tx sqlcommon.Tx) error {
		return fn(repo{executor: tx})
	})
}

func (r repo) selectFlags(ctx context.Context, ids []uuid.UUID) ([]model.MessageFlags, error) {
	var dtos []model.MessageFlags

	stmt := ps.SELECT(table.MessageFlags.AllColumns).
		FROM(table.MessageFlags).
		WHERE(table.MessageFlags.MessageID.IN(kernel.ULIDList(ids)...)).
		ORDER_BY(table.MessageFlags.Flag.ASC())
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, err
	}

	return dtos, nil
}

// flagsOf returns all flags of the messages, message without flags is
// not present in the map.
func (r repo) flagsOf(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]string, error) {
	res := make(map[uuid.UUID][]string, len(ids))
	if len(ids) == 0 {
		return res, nil
	}

	dtos, err := r.selectFlags(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, d := range dtos {
		id, err := foldercore.UUIDFromBlob(d.MessageID)
		if err != nil {
			return nil, err
		}
		res[id] = append(res[id], d.Flag)
	}

	return res, nil
}

func (r repo) GetByID(ctx context.Context, partial message.PartialMsgMask, id uuid.UUID) (*message.Msg, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.GetByID").End()

	msgs, err := r.GetByIDs(ctx, 0, message.PartialMsgFull, id)
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, message.ErrNotFound
	}

	return &msgs[0], nil
}

func (r repo) GetByIDs(ctx context.Context, modSeqGt folder.ModSeq, partial message.PartialMsgMask, ids ...uuid.UUID) ([]message.Msg, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.GetByIDs").End()

	if len(ids) == 0 {
		return []message.Msg{}, nil
	}

	var (
		msgs  []model.Messages
		parts []model.MessageParts
		flags []model.MessageFlags
	)

	// It is important to fetch flag -> part -> msg.
	// to ensure we won't see messages with missing parts and flags
	// because they are partially being deleted.

	var err error

	if partial.Has(message.PartialMsgFlags) {
		flags, err = r.selectFlags(ctx, ids)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: fmt.Errorf("find flags: %w", err)}
		}
	}

	if partial.Has(message.PartialMsgParts) {
		partsStmt := ps.SELECT(table.MessageParts.AllColumns).
			FROM(table.MessageParts).
			WHERE(table.MessageParts.MessageID.IN(kernel.ULIDList(ids)...)).
			ORDER_BY(table.MessageParts.Order.ASC())
		if err := r.executor.Query(ctx, partsStmt, &parts); err != nil {
			return nil, storeerrors.InternalError{Reason: fmt.Errorf("find parts: %w", err)}
		}
	}

	where := table.Messages.ID.IN(kernel.ULIDList(ids)...)
	if modSeqGt != 0 {
		where = where.AND(table.Messages.Modseq.GT(ps.Int(int64(modSeqGt))))
	}
	msgsStmt := ps.SELECT(messagecore.PartialMsgColumnList(partial)).
		FROM(table.Messages).
		WHERE(where)
	if err := r.executor.Query(ctx, msgsStmt, &msgs); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("find msgs: %w", err)}
	}

	type joined struct {
		msg   *model.Messages
		flags []model.MessageFlags
		parts []model.MessageParts
	}

	byID := make(map[uuid.UUID]*joined, len(msgs))
	for i := range msgs {
		id, err := foldercore.UUIDFromBlob(msgs[i].ID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		byID[id] = &joined{msg: &msgs[i]}
	}
	for _, p := range parts {
		id, err := foldercore.UUIDFromBlob(p.MessageID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		if jm, ok := byID[id]; ok {
			jm.parts = append(jm.parts, p)
		}
	}
	for _, f := range flags {
		id, err := foldercore.UUIDFromBlob(f.MessageID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		if jm, ok := byID[id]; ok {
			jm.flags = append(jm.flags, f)
		}
	}

	// Preserve the order of ids, callers rely on it (e.g. FETCH responses
	// are expected in sequence number order). Map iteration order is random.
	models := make([]message.Msg, 0, len(ids))
	for _, id := range ids {
		jm, ok := byID[id]
		if !ok {
			continue
		}
		// Guard against duplicate ids in the input.
		delete(byID, id)

		m, err := messagecore.AsModel(partial, jm.msg, jm.flags, jm.parts)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: fmt.Errorf("restore msg %v: %w", id, err)}
		}
		models = append(models, *m)
	}

	return models, nil
}

func (r repo) Create(ctx context.Context, msgs ...message.Msg) error {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.Create").End()

	return r.inTx(ctx, func(tx repo) error {
		for i := range msgs {
			msg, flags, parts, err := messagecore.AsDTO(&msgs[i])
			if err != nil {
				return storeerrors.InternalError{Reason: fmt.Errorf("as dto: %w", err)}
			}

			stmt := table.Messages.INSERT(table.Messages.AllColumns).MODEL(msg)
			if _, err := tx.executor.Exec(ctx, stmt); err != nil {
				// TODO: Foreign key constraints, etc.
				return storeerrors.InternalError{Reason: fmt.Errorf("create msg: %w", err)}
			}

			if _, err := tx.addFlags(ctx, flags); err != nil {
				return storeerrors.InternalError{Reason: fmt.Errorf("create flags: %w", err)}
			}

			if len(parts) == 0 {
				continue
			}
			stmt = table.MessageParts.INSERT(table.MessageParts.AllColumns).MODELS(parts)
			if _, err := tx.executor.Exec(ctx, stmt); err != nil {
				// TODO: Foreign key constraints, etc.
				return storeerrors.InternalError{Reason: fmt.Errorf("create parts: %w", err)}
			}
		}
		return nil
	})
}

// addFlags inserts flags, flags that already exist are ignored. Returns
// whether any flag was really added.
func (r repo) addFlags(ctx context.Context, flags []model.MessageFlags) (bool, error) {
	if len(flags) == 0 {
		return false, nil
	}

	stmt := table.MessageFlags.INSERT(table.MessageFlags.AllColumns).
		MODELS(flags).
		ON_CONFLICT(table.MessageFlags.MessageID, table.MessageFlags.Flag).
		DO_NOTHING()
	res, err := r.executor.Exec(ctx, stmt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}

	return n > 0, nil
}

// DeleteUnreferencedByIDs deletes the messages among ids that no folder entry
// references and returns their IDs. The reference check and the delete are one
// statement, so a folder entry created concurrently either keeps the message or
// is already visible here; message_id is never set to NULL by this path.
func (r repo) DeleteUnreferencedByIDs(ctx context.Context, ids ...uuid.UUID) ([]uuid.UUID, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.DeleteUnreferencedByIDs").End()

	if len(ids) == 0 {
		return nil, nil
	}

	var dtos []model.Messages
	stmt := table.Messages.DELETE().
		WHERE(table.Messages.ID.IN(kernel.ULIDList(ids)...).
			AND(ps.NOT(ps.EXISTS(
				ps.SELECT(ps.Int64(1)).
					FROM(table.FolderEntries).
					WHERE(table.FolderEntries.MessageID.EQ(table.Messages.ID)),
			)))).
		RETURNING(table.Messages.ID)
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("delete unreferenced msg: %w", err)}
	}

	deleted := make([]uuid.UUID, len(dtos))
	for i, d := range dtos {
		id, err := foldercore.UUIDFromBlob(d.ID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		deleted[i] = id
	}
	return deleted, nil
}

// acceptGuarded returns the modseq each message had when it passed the guard,
// plus the ids the guard rejected in input order. It only reads: the modseq is
// advanced separately, and only for messages that actually change, so a
// guard-accepted no-op is distinguishable from a real change.
//
// A nil modSeqLe means there is no guard: every message is accepted and
// nothing is rejected.
func (r repo) acceptGuarded(ctx context.Context, ids []uuid.UUID, modSeqLe *folder.ModSeq) (map[uuid.UUID]folder.ModSeq, []uuid.UUID, error) {
	prev := make(map[uuid.UUID]folder.ModSeq, len(ids))
	if len(ids) == 0 {
		return prev, nil, nil
	}

	// A nil guard must not add any modseq condition: a guessed value would
	// silently lock or reject messages that should not be touched.
	where := table.Messages.ID.IN(kernel.ULIDList(ids)...)
	if modSeqLe != nil {
		where = where.AND(table.Messages.Modseq.LT_EQ(ps.Int(int64(*modSeqLe))))
	}

	var dtos []model.Messages
	sel := ps.SELECT(table.Messages.ID, table.Messages.Modseq).
		FROM(table.Messages).
		WHERE(where)
	if err := r.executor.Query(ctx, sel, &dtos); err != nil {
		return nil, nil, storeerrors.InternalError{Reason: err}
	}
	for _, d := range dtos {
		id, err := foldercore.UUIDFromBlob(d.ID)
		if err != nil {
			return nil, nil, storeerrors.InternalError{Reason: err}
		}
		prev[id] = folder.ModSeq(d.Modseq)
	}

	// Ids the guard kept out of prev. Walking the input slice (not the map)
	// makes MODIFIED stable and predictable for the caller.
	return prev, messagecore.Rejected(ids, prev, modSeqLe), nil
}

// bumpMsgModSeq advances the modseq of ids to newModSeq. The modseq < newModSeq
// clause keeps a concurrent writer that already took a higher value from being
// moved backwards.
func (r repo) bumpMsgModSeq(ctx context.Context, ids []uuid.UUID, newModSeq folder.ModSeq) error {
	if len(ids) == 0 {
		return nil
	}

	stmt := table.Messages.UPDATE().
		SET(
			table.Messages.Modseq.SET(ps.Int(int64(newModSeq))),
			table.Messages.UpdatedAt.SET(ps.Int64(time.Now().UnixMilli())),
		).
		WHERE(table.Messages.ID.IN(kernel.ULIDList(ids)...).
			AND(table.Messages.Modseq.LT(ps.Int(int64(newModSeq)))))
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("update modseq: %w", err)}
	}

	return nil
}

// fanOutFlagChange carries a flag change from messages to the folder entries
// that reference them and to the folders owning those entries, so that
// FETCH CHANGEDSINCE and the mailbox HIGHESTMODSEQ both observe it.
//
// created_at_modseq is left alone: it records when the entry appeared and must
// not move on a flag change.
func (r repo) fanOutFlagChange(ctx context.Context, changedIDs []uuid.UUID, newModSeq folder.ModSeq) error {
	if len(changedIDs) == 0 {
		return nil
	}

	upd := table.FolderEntries.UPDATE().
		SET(table.FolderEntries.Modseq.SET(
			kernel.Greatest(table.FolderEntries.Modseq, ps.Int(int64(newModSeq))),
		)).
		WHERE(table.FolderEntries.MessageID.IN(kernel.ULIDList(changedIDs)...))
	if _, err := r.executor.Exec(ctx, upd); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("touch entries: %w", err)}
	}

	// The folder id is a BLOB, so it is scanned into the generated model and
	// converted rather than into a []uuid.UUID. DISTINCT() is a method on the
	// select, not a wrapper around the column.
	var folderRows []model.FolderEntries
	sel := ps.SELECT(table.FolderEntries.FolderID).DISTINCT().
		FROM(table.FolderEntries).
		WHERE(table.FolderEntries.MessageID.IN(kernel.ULIDList(changedIDs)...))
	if err := r.executor.Query(ctx, sel, &folderRows); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("select folders: %w", err)}
	}
	folderIDs := make([]uuid.UUID, 0, len(folderRows))
	for _, row := range folderRows {
		id, err := foldercore.UUIDFromBlob(row.FolderID)
		if err != nil {
			return storeerrors.InternalError{Reason: err}
		}
		folderIDs = append(folderIDs, id)
	}
	if len(folderIDs) == 0 {
		return nil
	}

	// The counter bump is duplicated from folderpostgres.BumpHighestModSeq
	// rather than shared: a repository package must not import another
	// repository package. Keep the two statements identical.
	bump := table.ImapFolders.UPDATE().
		SET(table.ImapFolders.HighestModseq.SET(
			kernel.Greatest(table.ImapFolders.HighestModseq, ps.Int(int64(newModSeq))),
		)).
		WHERE(table.ImapFolders.FolderID.IN(kernel.ULIDList(folderIDs)...))
	if _, err := r.executor.Exec(ctx, bump); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("bump highest modseq: %w", err)}
	}

	return nil
}

func (r repo) AddFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe *folder.ModSeq, newModSeq folder.ModSeq) (message.FlagResult, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.AddFlags").End()

	res := message.FlagResult{Changed: make(map[uuid.UUID]message.MsgFlags, len(ids))}
	if len(ids) == 0 {
		return res, nil
	}

	err := r.inTx(ctx, func(tx repo) error {
		accepted, rejected, err := tx.acceptGuarded(ctx, ids, modSeqLe)
		if err != nil {
			return err
		}
		res.Rejected = rejected

		// An empty flag list changes no flags, but the guard still had to be
		// evaluated: the caller needs the rejected ids for MODIFIED.
		if len(flags) == 0 {
			return nil
		}

		var changedIDs []uuid.UUID
		for id := range accepted {
			added, err := tx.addFlags(ctx, messagecore.FlagsAsDTO(id, flags))
			if err != nil {
				return storeerrors.InternalError{Reason: fmt.Errorf("create flags: %w", err)}
			}
			if added {
				changedIDs = append(changedIDs, id)
			}
		}

		if err := tx.bumpMsgModSeq(ctx, changedIDs, newModSeq); err != nil {
			return err
		}
		if err := tx.fanOutFlagChange(ctx, changedIDs, newModSeq); err != nil {
			return err
		}

		allFlags, err := tx.flagsOf(ctx, changedIDs)
		if err != nil {
			return storeerrors.InternalError{Reason: fmt.Errorf("select flags: %w", err)}
		}
		for _, id := range changedIDs {
			res.Changed[id] = message.MsgFlags{
				ID:             id,
				Flags:          allFlags[id],
				ModSeq:         newModSeq,
				PreviousModSeq: accepted[id],
			}
		}
		return nil
	})
	if err != nil {
		return message.FlagResult{}, err
	}

	return res, nil
}

func (r repo) ReplaceFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe *folder.ModSeq, newModSeq folder.ModSeq) (message.FlagResult, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.ReplaceFlags").End()

	res := message.FlagResult{Changed: make(map[uuid.UUID]message.MsgFlags, len(ids))}
	if len(ids) == 0 {
		return res, nil
	}

	err := r.inTx(ctx, func(tx repo) error {
		accepted, rejected, err := tx.acceptGuarded(ctx, ids, modSeqLe)
		if err != nil {
			return err
		}
		res.Rejected = rejected
		if len(accepted) == 0 {
			return nil
		}

		acceptedIDs := make([]uuid.UUID, 0, len(accepted))
		for id := range accepted {
			acceptedIDs = append(acceptedIDs, id)
		}

		stmt := table.MessageFlags.DELETE().
			WHERE(table.MessageFlags.MessageID.IN(kernel.ULIDList(acceptedIDs)...))
		if _, err := tx.executor.Exec(ctx, stmt); err != nil {
			return storeerrors.InternalError{Reason: fmt.Errorf("delete flags: %w", err)}
		}

		for _, id := range acceptedIDs {
			if _, err := tx.addFlags(ctx, messagecore.FlagsAsDTO(id, flags)); err != nil {
				return storeerrors.InternalError{Reason: fmt.Errorf("create flags: %w", err)}
			}
		}

		// Replace unconditionally rewrites the flag set, so every guarded id
		// counts as changed and gets the new modseq.
		if err := tx.bumpMsgModSeq(ctx, acceptedIDs, newModSeq); err != nil {
			return err
		}
		if err := tx.fanOutFlagChange(ctx, acceptedIDs, newModSeq); err != nil {
			return err
		}

		for _, id := range acceptedIDs {
			res.Changed[id] = message.MsgFlags{
				ID:             id,
				Flags:          flags,
				ModSeq:         newModSeq,
				PreviousModSeq: accepted[id],
			}
		}
		return nil
	})
	if err != nil {
		return message.FlagResult{}, err
	}

	return res, nil
}

func (r repo) DeleteFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe *folder.ModSeq, newModSeq folder.ModSeq) (message.FlagResult, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.DeleteFlags").End()

	res := message.FlagResult{Changed: make(map[uuid.UUID]message.MsgFlags, len(ids))}
	if len(ids) == 0 {
		return res, nil
	}

	err := r.inTx(ctx, func(tx repo) error {
		accepted, rejected, err := tx.acceptGuarded(ctx, ids, modSeqLe)
		if err != nil {
			return err
		}
		res.Rejected = rejected

		// An empty flag list deletes nothing, but the guard still had to be
		// evaluated: the caller needs the rejected ids for MODIFIED.
		if len(accepted) == 0 || len(flags) == 0 {
			return nil
		}

		acceptedIDs := make([]uuid.UUID, 0, len(accepted))
		for id := range accepted {
			acceptedIDs = append(acceptedIDs, id)
		}

		var deleted []model.MessageFlags
		stmt := table.MessageFlags.DELETE().
			WHERE(table.MessageFlags.MessageID.IN(kernel.ULIDList(acceptedIDs)...).
				AND(table.MessageFlags.Flag.IN(kernel.StringValues(flags)...))).
			RETURNING(table.MessageFlags.MessageID)
		if err := tx.executor.Query(ctx, stmt, &deleted); err != nil {
			return storeerrors.InternalError{Reason: fmt.Errorf("delete flags: %w", err)}
		}

		seen := make(map[uuid.UUID]struct{}, len(deleted))
		var changedIDs []uuid.UUID
		for _, d := range deleted {
			id, err := foldercore.UUIDFromBlob(d.MessageID)
			if err != nil {
				return storeerrors.InternalError{Reason: err}
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			changedIDs = append(changedIDs, id)
		}

		if err := tx.bumpMsgModSeq(ctx, changedIDs, newModSeq); err != nil {
			return err
		}
		if err := tx.fanOutFlagChange(ctx, changedIDs, newModSeq); err != nil {
			return err
		}

		allFlags, err := tx.flagsOf(ctx, changedIDs)
		if err != nil {
			return storeerrors.InternalError{Reason: fmt.Errorf("select flags: %w", err)}
		}
		for _, id := range changedIDs {
			res.Changed[id] = message.MsgFlags{
				ID:             id,
				Flags:          allFlags[id],
				ModSeq:         newModSeq,
				PreviousModSeq: accepted[id],
			}
		}
		return nil
	})
	if err != nil {
		return message.FlagResult{}, err
	}

	return res, nil
}

func (r repo) TouchMsgs(ctx context.Context, ids []uuid.UUID, newModSeq folder.ModSeq) error {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.TouchMsgs").End()

	if len(ids) == 0 {
		return nil
	}

	stmt := table.Messages.UPDATE().
		SET(
			table.Messages.Modseq.SET(kernel.Greatest(table.Messages.Modseq, ps.Int(int64(newModSeq)))),
			table.Messages.UpdatedAt.SET(ps.Int64(time.Now().UnixMilli())),
		).
		WHERE(table.Messages.ID.IN(kernel.ULIDList(ids)...))
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("update modseq: %w", err)}
	}

	return nil
}

func (r repo) ClaimUnreferencedExternalIDs(ctx context.Context, ids []string) ([]string, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.ClaimUnreferencedExternalIDs").End()
	return r.claimExternalIDs(ctx, ids, nil)
}

func (r repo) ClaimExpiredOrphanExternalIDs(ctx context.Context, ids []string, olderThan time.Time) ([]string, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.ClaimExpiredOrphanExternalIDs").End()
	return r.claimExternalIDs(ctx, ids, &olderThan)
}

func (r repo) claimExternalIDs(ctx context.Context, ids []string, olderThan *time.Time) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	var dtos []model.MessagesExternalIDCounters
	condition := table.MessagesExternalIDCounters.ExternalID.IN(kernel.StringValues(ids)...).
		AND(table.MessagesExternalIDCounters.Copies.EQ(ps.Int(0)))
	if olderThan != nil {
		condition = condition.AND(table.MessagesExternalIDCounters.PendingSince.IS_NOT_NULL()).
			AND(table.MessagesExternalIDCounters.PendingSince.LT(ps.Int(olderThan.Unix())))
	}
	stmt := table.MessagesExternalIDCounters.DELETE().
		WHERE(condition).
		RETURNING(table.MessagesExternalIDCounters.ExternalID)
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("claim external ids: %w", err)}
	}

	claimed := make([]string, len(dtos))
	for i, d := range dtos {
		claimed[i] = d.ExternalID
	}
	return claimed, nil
}

// OrphanExternalIDs returns tombstoned ids (copies = 0) whose grace period
// started before olderThan, up to limit. Rows without a stamp are left alone.
func (r repo) OrphanExternalIDs(ctx context.Context, olderThan time.Time, limit int) ([]string, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.OrphanExternalIDs").End()

	// A non-positive limit would drop the LIMIT clause entirely rather than
	// bounding anything, so treat it as "nothing to do".
	if limit <= 0 {
		return nil, nil
	}

	var dtos []model.MessagesExternalIDCounters

	// pending_since is Unix seconds. NULL means "unknown", not "long ago": the
	// decrement trigger clears the stamp when an adoption raises copies back above
	// zero, so a zero row with no stamp may be a cancelled tombstone whose file a
	// part still references. 00002 backfills pre-existing zero rows, so the only
	// NULLs left are those cancelled tombstones. Such rows are excluded;
	// reclaiming them could delete a live blob.
	//
	// The stamp represents an entire second; exclude the cutoff second because
	// its actual timestamp could be newer than the cutoff. The claim uses the
	// same strict comparison so a refreshed tombstone cannot bypass the grace.
	stmt := ps.SELECT(table.MessagesExternalIDCounters.ExternalID).
		FROM(table.MessagesExternalIDCounters).
		WHERE(table.MessagesExternalIDCounters.Copies.EQ(ps.Int(0)).
			AND(table.MessagesExternalIDCounters.PendingSince.IS_NOT_NULL()).
			AND(table.MessagesExternalIDCounters.PendingSince.LT(
				ps.Int(olderThan.Unix()),
			))).
		ORDER_BY(table.MessagesExternalIDCounters.ExternalID.ASC()).
		LIMIT(int64(limit))
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("orphan external ids: %w", err)}
	}

	ids := make([]string, len(dtos))
	for i, d := range dtos {
		ids[i] = d.ExternalID
	}
	return ids, nil
}

func (r repo) RegisterOrphanBlob(ctx context.Context, id string) error {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.RegisterOrphanBlob").End()

	stmt := table.MessagesExternalIDCounters.INSERT(
		table.MessagesExternalIDCounters.ExternalID,
		table.MessagesExternalIDCounters.Copies,
		table.MessagesExternalIDCounters.PendingSince,
	).VALUES(id, ps.Int(0), ps.Int(time.Now().Unix())).
		ON_CONFLICT(table.MessagesExternalIDCounters.ExternalID).DO_NOTHING()
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("register orphan blob: %w", err)}
	}
	return nil
}

// DanglingMsgIDs returns messages not referenced by any folder entry.
//
// XXX: Racy with message creation if message and its entries are not stored
// atomically.
func (r repo) DanglingMsgIDs(ctx context.Context, limit int) ([]uuid.UUID, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.repository.postgres.DanglingMsgIDs").End()

	var dtos []model.Messages
	stmt := ps.SELECT(table.Messages.ID).
		FROM(table.Messages).
		WHERE(ps.NOT(ps.EXISTS(
			ps.SELECT(ps.Int64(1)).
				FROM(table.FolderEntries).
				WHERE(table.FolderEntries.MessageID.EQ(table.Messages.ID)),
		))).
		ORDER_BY(table.Messages.ID.ASC()).
		LIMIT(int64(limit))
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	ids := make([]uuid.UUID, len(dtos))
	for i, d := range dtos {
		id, err := foldercore.UUIDFromBlob(d.ID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		ids[i] = id
	}
	return ids, nil
}
