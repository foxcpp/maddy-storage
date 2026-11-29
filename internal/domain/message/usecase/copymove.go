package messageusecase

import (
	"context"
	"fmt"
	"runtime/trace"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"go.uber.org/zap"
)

type CopyData struct {
	Source        *folder.Folder
	Target        *folder.Folder
	TargetIMAP    *folder.IMAPFolder
	SourceEntries []folder.Entry
	TargetEntries []folder.Entry
	ModSeq        folder.ModSeq
}

func (uc *Usecase) Copy(ctx context.Context, accountID uuid.UUID, ids folder.Range, sourceID uuid.UUID, targetPath string) (*CopyData, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.Copy").End()

	log := contextlib.Logger(ctx)

	sourceFolder, err := uc.repos.Folder().GetByID(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if sourceFolder.AccountID != accountID {
		return nil, folder.ErrNotFound
	}
	targetFolder, err := uc.repos.Folder().GetByPath(ctx, accountID, targetPath)
	if err != nil {
		return nil, err
	}
	targetIMAP, err := uc.repos.IMAPFolder().GetIMAPFolder(ctx, targetFolder.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to find IMAP folder: %w", err)
	}

	log = log.With(
		zap.Stringer("source_folder_id", sourceFolder.ID),
		zap.Stringer("target_folder_id", targetFolder.ID),
	)

	sourceEntries, err := uc.repos.Folder().GetEntryByRange(ctx, sourceFolder.ID, ids, false)
	if err != nil {
		return nil, err
	}
	msgIDs := make([]uuid.UUID, 0, len(sourceEntries))
	for _, sourceEntry := range sourceEntries {
		msgIDs = append(msgIDs, sourceEntry.MsgID)
	}

	copyData := &CopyData{
		Source:     sourceFolder,
		Target:     targetFolder,
		TargetIMAP: &targetIMAP,
	}

	var sourceToTargetEnt map[uuid.UUID]*folder.Entry

	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		// Avoiding deadlocks, order matters.
		// 1. NextModSeq
		copyModSeq, err := repos.IMAPFolder().NextModSeq(ctx, accountID)
		if err != nil {
			return fmt.Errorf("modseq: %w", err)
		}
		copyData.ModSeq = copyModSeq

		// Read source parts inside the write transaction: cleanup cannot delete
		// the source between this read and committing the new references.
		msgs, err := repos.Message().GetByIDs(ctx, 0, message.PartialMsgFull, msgIDs...)
		if err != nil {
			return fmt.Errorf("fetch source messages: %w", err)
		}
		// Some messages might already have been deleted; skip them below.
		oldToNewMsgID := make(map[uuid.UUID]uuid.UUID, len(msgs))
		for i, msg := range msgs {
			oldID := msg.ID
			msgs[i] = *msg.Copy(copyModSeq)
			oldToNewMsgID[oldID] = msgs[i].ID
		}

		log.Debug("resolved uid range to entries", zap.Stringers("entries", sourceEntries))

		// 2. NextUID
		targetUIDs, err := repos.IMAPFolder().NextUID(ctx, targetFolder.ID, len(sourceEntries))
		if err != nil {
			// CONSISTENCY: Folder might be gone, will return folder.ErrNotFound
			return fmt.Errorf("nextuid: %w", err)
		}
		targetEntries := make([]folder.Entry, 0, len(msgs))
		sourceToTargetEnt = make(map[uuid.UUID]*folder.Entry, len(msgs))
		for i, e := range sourceEntries {
			// CONSISTENCY: Some created entries might referer to non-existing messages now.
			newMsgID, ok := oldToNewMsgID[e.MsgID]
			if !ok {
				log.Info("message disappeared while copy is in progress", zap.Stringer("msg_id", e.MsgID))
				continue
			}
			targetEntries = append(targetEntries,
				folder.NewEntry(targetFolder.ID, newMsgID, targetUIDs[i], copyModSeq, time.Now()))
			sourceToTargetEnt[e.MsgID] = &targetEntries[len(targetEntries)-1]
		}

		log.Debug("created target entries", zap.Stringers("entries", targetEntries))

		// 3. Quota. Only the messages that actually survived the consistency
		// check are copied, so only they may be charged. The reservation and
		// the insert must share this transaction, or a failure leaves usage
		// charged for a copy that never happened.
		overrides, err := repos.Quota().GetAccountQuota(ctx, accountID)
		if err != nil {
			return fmt.Errorf("get account quota: %w", err)
		}
		eff := overrides.Effective(uc.cfg.DefaultQuotas)

		copied := make(map[uuid.UUID]struct{}, len(targetEntries))
		for _, e := range targetEntries {
			copied[e.MsgID] = struct{}{}
		}

		var delta quota.UsageDelta
		for i := range msgs {
			if _, ok := copied[msgs[i].ID]; !ok {
				continue
			}
			if eff.MaxMessageSize != 0 && msgs[i].TotalSize > eff.MaxMessageSize {
				return fmt.Errorf("message size %d exceeds limit %d: %w",
					msgs[i].TotalSize, eff.MaxMessageSize, ErrMessageTooLarge)
			}
			delta.MessagesCount++
			delta.StorageBytes += uint64(msgs[i].TotalSize)
		}

		if delta.MessagesCount != 0 {
			ok, err := repos.Quota().TryAddUsage(ctx, accountID, delta, uc.cfg.DefaultQuotas)
			if err != nil {
				return fmt.Errorf("add quota usage: %w", err)
			}
			if !ok {
				return fmt.Errorf("copy would exceed account quota: %w", ErrQuotaExceeded)
			}
		}

		// CONSISTENCY: Might create dangling messages if next operation fails, will be GC'ed later.
		// TODO: Might create messages that include missing external parts. Need to figure out
		// a way to defend against it.
		// 4. Message.Create
		if err := repos.Message().Create(ctx, msgs...); err != nil {
			return err
		}

		// 5. CreateEntry
		if err := repos.Folder().CreateEntry(ctx, targetEntries...); err != nil {
			return err
		}

		copyData.SourceEntries = sourceEntries
		copyData.TargetEntries = targetEntries

		log.Info("copied messages",
			zap.Int("count", len(copyData.TargetEntries)),
			zap.Uint64("modseq", uint64(copyModSeq)))

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("tx: %w", err)
	}

	if len(copyData.TargetEntries) < len(copyData.SourceEntries) {
		// Some messages disappeared during copy, need to filter.
		copyData.SourceEntries = copyData.SourceEntries[:0]
		copyData.TargetEntries = make([]folder.Entry, 0, len(copyData.TargetEntries))
		for _, entry := range sourceEntries {
			targetEnt, ok := sourceToTargetEnt[entry.MsgID]
			if !ok {
				continue
			}
			copyData.SourceEntries = append(copyData.SourceEntries, entry)
			copyData.TargetEntries = append(copyData.TargetEntries, *targetEnt)
		}
	}

	return copyData, nil
}

func (uc *Usecase) Move(ctx context.Context, accountID uuid.UUID,
	ids folder.Range, sourceID uuid.UUID, targetPath string,
	returnSeq bool,
) (*CopyData, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.Move").End()

	log := contextlib.Logger(ctx)

	sourceFolder, err := uc.repos.Folder().GetByID(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if sourceFolder.AccountID != accountID {
		return nil, folder.ErrNotFound
	}
	targetFolder, err := uc.repos.Folder().GetByPath(ctx, accountID, targetPath)
	if err != nil {
		return nil, err
	}
	targetIMAP, err := uc.repos.IMAPFolder().GetIMAPFolder(ctx, targetFolder.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to find IMAP folder: %w", err)
	}

	log = log.With(
		zap.Stringer("source_folder_id", sourceFolder.ID),
		zap.Stringer("target_folder_id", targetFolder.ID),
	)

	sourceEntries, err := uc.repos.Folder().GetEntryByRange(ctx, sourceFolder.ID, ids, returnSeq)
	if err != nil {
		return nil, err
	}

	log.Debug("resolved uid range to entries", zap.Stringers("entries", sourceEntries))

	copyData := &CopyData{
		Source:     sourceFolder,
		Target:     targetFolder,
		TargetIMAP: &targetIMAP,
	}

	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		// 1. NextModSeq
		moveModSeq, err := repos.IMAPFolder().NextModSeq(ctx, accountID)
		if err != nil {
			return fmt.Errorf("mext modseq: %w", err)
		}
		copyData.ModSeq = moveModSeq

		// 2. NextUID
		targetUIDs, err := repos.IMAPFolder().NextUID(ctx, targetFolder.ID, len(sourceEntries))
		if err != nil {
			// CONSISTENCY: Folder might be gone, will return folder.ErrNotFound
			return err
		}
		targetEntries := make([]folder.Entry, 0, len(targetUIDs))
		sourceIDs := make([]uuid.UUID, len(sourceEntries))
		for i, e := range sourceEntries {
			sourceIDs[i] = e.MsgID
			targetEntries = append(targetEntries,
				folder.NewEntry(targetFolder.ID, e.MsgID, targetUIDs[i], moveModSeq, time.Now()))
		}

		// 3. messages.TouchMsgs
		if err := repos.Message().TouchMsgs(ctx, sourceIDs, moveModSeq); err != nil {
			return fmt.Errorf("touch msgs: %w", err)
		}

		log.Debug("created target entries for move", zap.Stringers("entries", targetEntries))

		// 4. folder.ReplaceEntries.
		if err := repos.Folder().ReplaceEntries(ctx, sourceEntries, targetEntries, moveModSeq); err != nil {
			return fmt.Errorf("replace entries: %w", err)
		}

		copyData.SourceEntries = sourceEntries
		copyData.TargetEntries = targetEntries

		log.Info("moved messages",
			zap.Int("count", len(copyData.TargetEntries)),
			zap.Uint64("modseq", uint64(moveModSeq)))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("tx: %w", err)
	}

	return copyData, nil
}
