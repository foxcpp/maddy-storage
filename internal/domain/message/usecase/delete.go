package messageusecase

import (
	"context"
	"errors"
	"fmt"
	"runtime/trace"
	"slices"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"go.uber.org/zap"
)

// releaseBlob disposes of a blob written by an operation that is now failing or
// being rolled back. A generated name is private to the write, so deleting it
// outright is safe. A deduplicated name may belong to somebody else: only the
// writer that published it may release it, and only as a tombstone, because a
// concurrent writer may already have adopted it.
func (uc *Usecase) releaseBlob(ctx context.Context, id string, deduped, created bool) error {
	if id == "" {
		return nil
	}
	if !deduped {
		return uc.blobStore.Delete(ctx, id)
	}
	if !created {
		return nil
	}
	if err := uc.repos.Message().RegisterOrphanBlob(ctx, id); err != nil {
		return fmt.Errorf("register orphan blob %s: %w", id, err)
	}
	return nil
}

// reclaimBatchSize bounds one sweep so it cannot hold the write lock for long.
const reclaimBatchSize = 1000

// ReclaimOrphanBlobs removes deduplicated blobs published by writes that never
// produced a part row. Each candidate is locked through its conditional claim
// and unlink, serializing reclamation against writers publishing references.
//
// gracePeriod is how long a tombstone must have existed before it is eligible; it
// matches the retention CleanDeleted already uses. With second-resolution
// tombstones, positive grace periods may be extended by up to one second.
// Cancellation during unlink is returned, although the preceding committed
// claim cannot be rolled back and the file may remain without a tombstone.
func (uc *Usecase) ReclaimOrphanBlobs(ctx context.Context, gracePeriod time.Duration) error {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.ReclaimOrphanBlobs").End()

	log := contextlib.Logger(ctx)

	cutoff := time.Now().Add(-gracePeriod)
	if gracePeriod == 0 {
		// With no grace, include the current second despite its unknown fraction.
		cutoff = cutoff.Add(time.Second)
	}
	externalIDs, err := uc.repos.Message().OrphanExternalIDs(ctx, cutoff, reclaimBatchSize)
	if err != nil {
		return fmt.Errorf("fetch orphan blobs: %w", err)
	}

	claimed, removed := 0, 0
	for _, id := range externalIDs {
		wasClaimed, wasRemoved, err := uc.reclaimOrphanBlob(ctx, id, cutoff)
		if err != nil {
			return err
		}
		if wasClaimed {
			claimed++
		}
		if wasRemoved {
			removed++
		}
	}
	if claimed > 0 {
		log.Info("reclaimed orphan blobs", zap.Int("claimed", claimed), zap.Int("removed", removed))
	}
	return nil
}

func (uc *Usecase) reclaimOrphanBlob(ctx context.Context, externalID string, cutoff time.Time) (claimed, removed bool, err error) {
	release, err := uc.blobLocker.Lock(ctx, externalID)
	if err != nil {
		return false, false, fmt.Errorf("lock blob %s: %w", externalID, err)
	}
	defer func() { err = errors.Join(err, release()) }()

	var ids []string
	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		var err error
		ids, err = repos.Message().ClaimExpiredOrphanExternalIDs(ctx, []string{externalID}, cutoff)
		if err != nil {
			return fmt.Errorf("claim orphan blobs: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, false, err
	}

	if slices.Contains(ids, externalID) {
		claimed = true
	}
	if !claimed {
		return false, false, nil
	}

	err = uc.blobStore.Delete(ctx, externalID)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true, false, fmt.Errorf("delete orphan blob %s: %w", externalID, err)
	}
	if err != nil && !blob.IsNotFound(err) {
		contextlib.Logger(ctx).Error("failed to delete orphan blob", zap.String("external_id", externalID), zap.Error(err))
		return true, false, nil
	}
	return true, true, nil
}

func (uc *Usecase) deleteNewPart(ctx context.Context, p *message.NewPart) error {
	return uc.releaseBlob(ctx, p.ExternalID, p.Deduped, p.Created)
}

type DeletedMsg struct {
	MsgID             uuid.UUID
	SeqNum            uint32
	UID               uint32
	At                folder.ModSeq
	PreviouslyDeleted bool
}

// releaseUsage subtracts the entries that were just soft-deleted from the
// account usage counters. It must run inside the transaction that deleted
// them, and it must only be called with entries that were live until that
// transaction: releasing an already-released entry would understate usage.
//
// The message sizes are read through PartialMsgMinimal, which stays on the
// messages_metadata_cover index and avoids parsing the metadata columns.
func (uc *Usecase) releaseUsage(
	ctx context.Context, repos repos.Repos, accountID uuid.UUID, ent []folder.Entry,
) error {
	if len(ent) == 0 {
		return nil
	}

	msgIDs := make([]uuid.UUID, len(ent))
	for i := range ent {
		msgIDs[i] = ent[i].MsgID
	}

	msgs, err := repos.Message().GetByIDs(ctx, 0, message.PartialMsgMinimal, msgIDs...)
	if err != nil {
		return fmt.Errorf("get deleted message sizes: %w", err)
	}

	delta := quota.UsageDelta{MessagesCount: uint32(len(ent))}
	for i := range msgs {
		delta.StorageBytes += uint64(msgs[i].TotalSize)
	}

	if err := repos.Quota().RemoveUsage(ctx, accountID, delta); err != nil {
		return fmt.Errorf("release quota usage: %w", err)
	}

	return nil
}

func (uc *Usecase) DeleteByIDs(
	ctx context.Context, accountID, folderID uuid.UUID,
	msgIDs []uuid.UUID,
) ([]DeletedMsg, error) {
	deleted := make([]DeletedMsg, 0, len(msgIDs))

	err := uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		delModSeq, err := repos.IMAPFolder().NextModSeq(ctx, accountID)
		if err != nil {
			return fmt.Errorf("modseq: %w", err)
		}

		deletedEnts, err := repos.Folder().DeleteEntryByIDs(ctx, folderID, msgIDs, delModSeq)
		if err != nil {
			return fmt.Errorf("failed to delete %d entries from folder %v: %w", len(msgIDs), folderID, err)
		}

		// Quota. DeleteEntryByIDs returns only the rows it actually
		// soft-deleted, so its length is the exact number of entries that
		// stopped counting. The release must share this transaction, or the
		// usage counter drifts from the entries it describes.
		if err := uc.releaseUsage(ctx, repos, accountID, deletedEnts); err != nil {
			return err
		}

		for _, ent := range deletedEnts {
			deleted = append(deleted, DeletedMsg{
				MsgID:             ent.MsgID,
				SeqNum:            ent.SeqNum, // XXX: Not populated by DeleteEntryByIDs
				UID:               ent.IMAPUID,
				At:                ent.DeletedAtModSeq, // may not match delModSeq if the message is already deleted
				PreviouslyDeleted: false,
			})
		}
		contextlib.Logger(ctx).Info("messages soft-deleted",
			zap.Stringer("folder_id", folderID),
			zap.Stringer("account_id", accountID),
			zap.Uint64("modseq", uint64(delModSeq)),
			zap.Int("count", len(deletedEnts)),
		)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return deleted, nil
}

func (uc *Usecase) Delete(
	ctx context.Context, accountID, folderID uuid.UUID,
	flagged bool, ranges folder.Range, returnSeq bool,
) ([]DeletedMsg, error) {
	cond := searcher.Cond{
		FolderIDs: []uuid.UUID{folderID},
	}
	if !ranges.Empty() {
		cond.NumericIDs = []folder.Range{ranges}
	}
	if flagged {
		cond.Flag = []string{"\\Deleted"}
	}

	res, err := uc.searcher.Search(ctx, accountID, &cond, searcher.Opts{
		ReturnAll:     true,
		ReturnSeqNums: returnSeq,
		At:            ranges.At,
	})
	if err != nil {
		return nil, err
	}

	deleted := make([]DeletedMsg, 0, len(res.All))
	delIDs := make([]uuid.UUID, 0, len(res.All))
	seqByUID := make(map[uint32]uint32, len(res.All))
	for _, m := range res.All {
		if !m.DeletedAt.IsZero() {
			deleted = append(deleted, DeletedMsg{
				MsgID:             m.MessageID,
				SeqNum:            m.SeqNum,
				UID:               m.UID,
				PreviouslyDeleted: true,
			})
			continue
		}
		delIDs = append(delIDs, m.MessageID)
		seqByUID[m.UID] = m.SeqNum
	}
	if len(delIDs) == 0 {
		return deleted, nil
	}

	ents, err := uc.DeleteByIDs(ctx, accountID, folderID, delIDs)
	if err != nil {
		return nil, fmt.Errorf("delete by ids: %w", err)
	}

	for _, ent := range ents {
		deleted = append(deleted, DeletedMsg{
			MsgID:             ent.MsgID,
			SeqNum:            seqByUID[ent.UID], // it's kinda expensive to calculate seqnums twice
			UID:               ent.UID,
			PreviouslyDeleted: false,
		})
	}

	return deleted, nil
}

// deleteMessagesWithBlobs deletes the message rows that no folder entry
// references anymore, leaving zero-reference tombstones, then claims and unlinks
// each name belonging to a deleted message under its lock. An interrupted claim
// leaves its tombstone available to a later orphan sweep.
func (uc *Usecase) deleteMessagesWithBlobs(ctx context.Context, msgIDs []uuid.UUID) (
	deleted []uuid.UUID, totalSize, externalSize uint64, err error,
) {
	if len(msgIDs) == 0 {
		return nil, 0, 0, nil
	}

	var externalIDs []string
	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		var err error
		deleted, externalIDs, totalSize, externalSize, err = deleteUnreferencedMessages(ctx, repos, msgIDs)
		return err
	})
	if err != nil {
		return nil, 0, 0, err
	}
	if len(deleted) < len(msgIDs) {
		contextlib.Logger(ctx).Debug("kept messages still referenced by a folder entry",
			zap.Int("selected", len(msgIDs)),
			zap.Int("deleted", len(deleted)))
	}

	// Only the blobs of messages this pass really deleted may go away.
	if err := uc.deleteBlobs(ctx, externalIDs); err != nil {
		return deleted, totalSize, externalSize, err
	}
	return deleted, totalSize, externalSize, nil
}

// deleteUnreferencedMessages removes, on the given transaction, the messages
// among msgIDs that no folder entry references anymore. It returns their IDs
// together with the external blob names and total sizes they owned. Parts are
// read before the delete because the cascade removes them.
func deleteUnreferencedMessages(ctx context.Context, repos repos.Repos, msgIDs []uuid.UUID) (
	deleted []uuid.UUID, externalIDs []string, totalSize, externalSize uint64, err error,
) {
	if len(msgIDs) == 0 {
		return nil, nil, 0, 0, nil
	}

	msgs, err := repos.Message().GetByIDs(ctx, 0, message.PartialMsgParts, msgIDs...)
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("failed to fetch messages for deletion: %w", err)
	}
	msgByID := make(map[uuid.UUID]*message.Msg, len(msgs))
	for i := range msgs {
		msgByID[msgs[i].ID] = &msgs[i]
	}

	deleted, err = repos.Message().DeleteUnreferencedByIDs(ctx, msgIDs...)
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("failed to delete messages from db: %w", err)
	}
	for _, id := range deleted {
		msg, ok := msgByID[id]
		if !ok {
			continue
		}
		for _, p := range msg.Parts {
			totalSize += uint64(p.TotalSize())
			if p.ExternalBlobID == "" {
				continue
			}
			externalSize += uint64(p.TotalSize())
			externalIDs = append(externalIDs, p.ExternalBlobID)
		}
	}
	return deleted, externalIDs, totalSize, externalSize, nil
}

// deleteBlobs claims and unlinks each distinct name in turn under its lock,
// continuing past individual failures.
func (uc *Usecase) deleteBlobs(ctx context.Context, externalIDs []string) error {
	var deleteErrs error
	seen := make(map[string]struct{}, len(externalIDs))
	for _, id := range externalIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		deleteErrs = errors.Join(deleteErrs, uc.claimAndDeleteBlob(ctx, id))
	}

	return deleteErrs
}

func (uc *Usecase) claimAndDeleteBlob(ctx context.Context, id string) (err error) {
	release, err := uc.blobLocker.Lock(ctx, id)
	if err != nil {
		return fmt.Errorf("lock blob %s: %w", id, err)
	}
	defer func() { err = errors.Join(err, release()) }()

	var claimed []string
	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		var claimErr error
		claimed, claimErr = repos.Message().ClaimUnreferencedExternalIDs(ctx, []string{id})
		if claimErr != nil {
			return fmt.Errorf("claim external blob %s: %w", id, claimErr)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, name := range claimed {
		if name == id {
			if err := uc.blobStore.Delete(ctx, id); err != nil && !blob.IsNotFound(err) {
				deleteErr := fmt.Errorf("delete blob %s: %w", id, err)
				if registerErr := uc.repos.Message().RegisterOrphanBlob(context.WithoutCancel(ctx), id); registerErr != nil {
					return errors.Join(deleteErr, fmt.Errorf("restore orphan blob %s: %w", id, registerErr))
				}
				return deleteErr
			}
			break
		}
	}
	return nil
}

// CleanDanglingMessages removes messages that no folder entry references and
// reclaims their blobs. The delete is conditional, so a message that gained an
// entry between the selection and the deletion survives. Like CleanDeleted it
// must not adjust quota usage: the entries were released when they were
// soft-deleted, before they became dangling.
func (uc *Usecase) CleanDanglingMessages(ctx context.Context) error {
	msgIDs, err := uc.repos.Message().DanglingMsgIDs(ctx, 1000)
	if err != nil {
		return fmt.Errorf("failed to fetch dangling messages for deletion: %w", err)
	}
	if len(msgIDs) == 0 {
		return nil
	}

	deleted, removedSize, removedSizeExternal, err := uc.deleteMessagesWithBlobs(ctx, msgIDs)
	if err != nil {
		return err
	}

	contextlib.Logger(ctx).Info("dangling messages deleted from db and storage",
		zap.Int("count", len(deleted)),
		zap.Uint64("size", removedSize),
		zap.Uint64("external_size", removedSizeExternal),
	)

	return nil
}

// CleanDeleted permanently removes expired soft-deleted entries of one folder
// and the messages nothing references anymore, then reclaims the blobs of the
// deleted messages. It must not adjust quota usage: every entry it removes was
// already released when it was soft-deleted, so adjusting again would
// double-count.
func (uc *Usecase) CleanDeleted(ctx context.Context, accountID, folderID uuid.UUID) error {
	// Entry removal and the message delete share one write transaction on purpose: a
	// moved message is referenced by both the moved-from and the destination entry,
	// so deleting it unconditionally while the moved-from entry expires would detach
	// the live destination (message_id becomes NULL) and its parts. Likewise, an
	// entry the sweep has not purged yet still pins its message, whatever state it
	// is in, so it must disappear in the same commit that decides message ownership.

	cutoff := time.Now().Add(-uc.cfg.DeletedEntryRetention)
	ents, err := uc.repos.Folder().DeletedEntries(ctx, folderID, cutoff, 100)
	if err != nil {
		return fmt.Errorf("failed to fetch deleted entries for folder %v: %w", folderID, err)
	}
	if len(ents) == 0 {
		return nil
	}

	uids := make([]uint32, 0, len(ents))
	msgIDs := make([]uuid.UUID, 0, len(ents))
	seenMsg := make(map[uuid.UUID]struct{}, len(ents))
	for _, ent := range ents {
		uids = append(uids, ent.IMAPUID)
		// Pre-existing cascade damage can leave message_id unset; the entry must
		// still be purged so the sweep makes progress.
		if ent.MsgID == (uuid.UUID{}) {
			continue
		}
		if _, ok := seenMsg[ent.MsgID]; ok {
			continue
		}
		seenMsg[ent.MsgID] = struct{}{}
		msgIDs = append(msgIDs, ent.MsgID)
	}

	// Parts are read inside the same write transaction, before the message delete
	// that cascades them away.
	var (
		purged              []folder.Entry
		removed             []uuid.UUID
		externalIDs         []string
		removedSize         uint64
		removedSizeExternal uint64
	)
	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		var err error
		purged, err = repos.Folder().PurgeDeletedEntries(ctx, folderID, uids, cutoff)
		if err != nil {
			return fmt.Errorf("failed to purge deleted entries: %w", err)
		}
		removed, externalIDs, removedSize, removedSizeExternal, err = deleteUnreferencedMessages(ctx, repos, msgIDs)
		return err
	})
	if err != nil {
		return err
	}

	// The purge re-checks the cutoff, so a row could have changed between
	// inspection and the transaction. Every purged entry must still be one that
	// was inspected; anything else would mean the two decisions disagree.
	inspected := make(map[uint32]struct{}, len(uids))
	for _, uid := range uids {
		inspected[uid] = struct{}{}
	}
	for _, ent := range purged {
		if _, ok := inspected[ent.IMAPUID]; !ok {
			contextlib.Logger(ctx).Warn("purged a folder entry that was not inspected",
				zap.Stringer("folder_id", folderID),
				zap.Uint32("uid", ent.IMAPUID))
		}
	}
	if len(removed) < len(msgIDs) {
		contextlib.Logger(ctx).Debug("kept messages still referenced by a folder entry",
			zap.Int("selected", len(msgIDs)),
			zap.Int("deleted", len(removed)))
	}

	// Only the blobs of messages this sweep really deleted may go away.
	if err := uc.deleteBlobs(ctx, externalIDs); err != nil {
		return err
	}

	contextlib.Logger(ctx).Info("messages deleted from db and storage",
		zap.Stringer("account_id", accountID),
		zap.Stringer("folder_id", folderID),
		zap.Int("entries_purged", len(purged)),
		zap.Int("count", len(removed)),
		zap.Uint64("size", removedSize),
		zap.Uint64("external_size", removedSizeExternal),
	)

	return nil
}
