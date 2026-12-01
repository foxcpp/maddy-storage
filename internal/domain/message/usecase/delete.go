package messageusecase

import (
	"context"
	"errors"
	"fmt"
	"runtime/trace"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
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
	ids, err := uc.repos.Message().OrphanExternalIDs(ctx, cutoff, reclaimBatchSize)
	if err != nil {
		return fmt.Errorf("fetch orphan blobs: %w", err)
	}
	claimed, removed := 0, 0
	for _, id := range ids {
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

func (uc *Usecase) reclaimOrphanBlob(ctx context.Context, id string, cutoff time.Time) (claimed, removed bool, err error) {
	release, err := uc.blobLocker.Lock(ctx, id)
	if err != nil {
		return false, false, fmt.Errorf("lock blob %s: %w", id, err)
	}
	defer func() { err = errors.Join(err, release()) }()

	var ids []string
	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		var claimErr error
		ids, claimErr = repos.Message().ClaimExpiredOrphanExternalIDs(ctx, []string{id}, cutoff)
		if claimErr != nil {
			return fmt.Errorf("claim orphan blobs: %w", claimErr)
		}
		return nil
	})
	if err != nil {
		return false, false, err
	}
	for _, claimedID := range ids {
		if claimedID == id {
			claimed = true
			break
		}
	}
	if !claimed {
		return false, false, nil
	}
	if deleteErr := uc.blobStore.Delete(ctx, id); errors.Is(deleteErr, context.Canceled) || errors.Is(deleteErr, context.DeadlineExceeded) {
		return true, false, fmt.Errorf("delete orphan blob %s: %w", id, deleteErr)
	} else if deleteErr != nil && !blob.IsNotFound(deleteErr) {
		contextlib.Logger(ctx).Error("failed to delete orphan blob", zap.String("external_id", id), zap.Error(deleteErr))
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

// deleteMessagesWithBlobs deletes message rows first, leaving zero-reference
// tombstones, then claims and unlinks each name under its lock. An interrupted
// claim leaves its tombstone available to a later orphan sweep.
func (uc *Usecase) deleteMessagesWithBlobs(ctx context.Context, msgIDs []uuid.UUID, externalIDs []string) error {
	if len(msgIDs) == 0 {
		return nil
	}

	err := uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		if err := repos.Message().DeleteByID(ctx, msgIDs...); err != nil {
			return fmt.Errorf("failed to delete messages from db: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	var deleteErrs error
	seen := make(map[string]struct{}, len(externalIDs))
	for _, id := range externalIDs {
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

func (uc *Usecase) CleanDanglingMessages(ctx context.Context) error {
	msgIDs, err := uc.repos.Message().DanglingMsgIDs(ctx, 1000)
	if err != nil {
		return fmt.Errorf("failed to fetch dangling messages for deletion: %w", err)
	}
	if len(msgIDs) == 0 {
		return nil
	}
	msgs, err := uc.repos.Message().GetByIDs(ctx, 0, message.PartialMsgParts, msgIDs...)
	if err != nil {
		return fmt.Errorf("failed to fetch messages for deletion: %w", err)
	}
	if len(msgs) == 0 {
		return nil
	}

	removedSize := uint64(0)
	removedSizeExternal := uint64(0)

	externalIDs := make([]string, 0, len(msgs)*2)
	for _, msg := range msgs {
		for _, p := range msg.Parts {
			removedSize += uint64(p.TotalSize())
			if p.ExternalBlobID == "" {
				continue
			}
			removedSizeExternal += uint64(p.TotalSize())
			externalIDs = append(externalIDs, p.ExternalBlobID)
		}
	}

	if err := uc.deleteMessagesWithBlobs(ctx, msgIDs, externalIDs); err != nil {
		return err
	}

	contextlib.Logger(ctx).Info("dangling messages deleted from db and storage",
		zap.Int("count", len(msgIDs)),
		zap.Uint64("size", removedSize),
		zap.Uint64("external_size", removedSizeExternal),
	)

	return nil
}

func (uc *Usecase) CleanDeleted(ctx context.Context, accountID, folderID uuid.UUID) error {
	ents, err := uc.repos.Folder().DeletedEntries(ctx, folderID, time.Now().Add(-time.Hour), 100)
	if err != nil {
		return fmt.Errorf("failed to fetch deleted entries for folder %v: %w", folderID, err)
	}
	if len(ents) == 0 {
		return nil
	}

	msgIDs := make([]uuid.UUID, 0, len(ents))
	for _, ent := range ents {
		msgIDs = append(msgIDs, ent.MsgID)
	}
	msgs, err := uc.repos.Message().GetByIDs(ctx, 0, message.PartialMsgParts, msgIDs...)
	if err != nil {
		return fmt.Errorf("failed to fetch messages for deletion: %w", err)
	}
	if len(msgs) == 0 {
		return nil
	}

	removedSize := uint64(0)
	removedSizeExternal := uint64(0)

	externalIDs := make([]string, 0, len(msgs)*2)
	for _, msg := range msgs {
		for _, p := range msg.Parts {
			removedSize += uint64(p.TotalSize())
			if p.ExternalBlobID == "" {
				continue
			}
			removedSizeExternal += uint64(p.TotalSize())
			externalIDs = append(externalIDs, p.ExternalBlobID)
		}
	}

	if err := uc.deleteMessagesWithBlobs(ctx, msgIDs, externalIDs); err != nil {
		return err
	}

	contextlib.Logger(ctx).Info("messages deleted from db and storage",
		zap.Stringer("account_id", accountID),
		zap.Stringer("folder_id", folderID),
		zap.Int("count", len(msgIDs)),
		zap.Uint64("size", removedSize),
		zap.Uint64("external_size", removedSizeExternal),
	)

	return nil
}
