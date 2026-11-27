package messageusecase

import (
	"context"
	"fmt"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/oklog/ulid/v2"
	"go.uber.org/zap"
)

func (uc *Usecase) deleteNewPart(ctx context.Context, p *message.NewPart) error {
	if p.ExternalID != "" {
		return uc.blobStore.Delete(ctx, p.ExternalID)
	}
	return nil
}

type DeletedMsg struct {
	MsgID             ulid.ULID
	SeqNum            uint32
	UID               uint32
	At                folder.ModSeq
	PreviouslyDeleted bool
}

func (uc *Usecase) DeleteByIDs(
	ctx context.Context, accountID, folderID ulid.ULID,
	msgIDs []ulid.ULID,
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
	ctx context.Context, accountID, folderID ulid.ULID,
	flagged bool, ranges folder.Range, returnSeq bool,
) ([]DeletedMsg, error) {
	cond := searcher.Cond{
		FolderIDs: []ulid.ULID{folderID},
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
	delIDs := make([]ulid.ULID, 0, len(res.All))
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

func (uc *Usecase) deleteExternalIDs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	ids, err := uc.repos.Message().DeletableExternalIDs(ctx, ids)
	if err != nil {
		return err
	}

	for _, id := range ids {
		if err := uc.blobStore.Delete(ctx, id); err != nil {
			return fmt.Errorf("delete blob %s: %w", id, err)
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

	if len(externalIDs) > 0 {
		if err := uc.deleteExternalIDs(ctx, externalIDs); err != nil {
			return err
		}
	}

	if err := uc.repos.Message().DeleteByID(ctx, msgIDs...); err != nil {
		return fmt.Errorf("failed to delete messages from db: %w", err)
	}

	contextlib.Logger(ctx).Info("dangling messages deleted from db and storage",
		zap.Int("count", len(msgIDs)),
		zap.Uint64("size", removedSize),
		zap.Uint64("external_size", removedSizeExternal),
	)

	return nil
}

func (uc *Usecase) CleanDeleted(ctx context.Context, accountID, folderID ulid.ULID) error {
	ents, err := uc.repos.Folder().DeletedEntries(ctx, folderID, time.Now().Add(-time.Hour), 100)
	if err != nil {
		return fmt.Errorf("failed to fetch deleted entries for folder %v: %w", folderID, err)
	}
	if len(ents) == 0 {
		return nil
	}

	msgIDs := make([]ulid.ULID, 0, len(ents))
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

	if len(externalIDs) > 0 {
		if err := uc.deleteExternalIDs(ctx, externalIDs); err != nil {
			return err
		}
	}

	if err := uc.repos.Message().DeleteByID(ctx, msgIDs...); err != nil {
		return fmt.Errorf("failed to delete messages from db: %w", err)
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
