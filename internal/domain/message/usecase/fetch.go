package messageusecase

import (
	"context"
	"errors"
	"fmt"
	"runtime/trace"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

var ErrDangingFolderEntry = errors.New("message: some folder entries have no associated message available")

type FetchedMessage struct {
	Msg   message.Msg
	Entry folder.Entry
}

func (uc *Usecase) FetchByIDs(
	ctx context.Context, ids []uuid.UUID,
	partial message.PartialMsgMask,
) ([]message.Msg, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.FetchByIDs").End()

	msgs, err := uc.repos.Message().GetByIDs(ctx, folder.ModSeq(0), partial, ids...)
	if err != nil {
		return nil, fmt.Errorf("GetByIDs: %w", err)
	}

	for i := range msgs {
		uc.mangleRawMessage(ctx, &msgs[i])
	}

	return msgs, nil
}

func (uc *Usecase) Fetch(
	ctx context.Context, accountID, folderID uuid.UUID,
	ids folder.Range, modSeqGt folder.ModSeq, returnSeq bool,
	partial message.PartialMsgMask,
) ([]FetchedMessage, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.Fetch").End()

	entries, err := uc.repos.Folder().GetEntryByRange(ctx, folderID, ids, returnSeq)
	if err != nil {
		return nil, fmt.Errorf("GetEntryByRange: %w", err)
	}

	if len(entries) == 0 {
		return nil, nil
	}

	entByMsgID := make(map[uuid.UUID]folder.Entry, len(entries))
	msgIDs := make([]uuid.UUID, 0, len(entries))
	for _, ent := range entries {
		if ent.MsgID == (uuid.UUID{}) {
			contextlib.Logger(ctx).Info("folder entry without MsgID returned",
				zap.Stringer("folder_id", folderID),
				zap.Uint32("uid", ent.IMAPUID),
			)
			return nil, ErrDangingFolderEntry
		}
		entByMsgID[ent.MsgID] = ent
		msgIDs = append(msgIDs, ent.MsgID)
	}

	msgs, err := uc.repos.Message().GetByIDs(ctx, modSeqGt, partial, msgIDs...)
	if err != nil {
		return nil, fmt.Errorf("GetByIDs: %w", err)
	}

	for i := range msgs {
		uc.mangleRawMessage(ctx, &msgs[i])
	}

	fetched := make([]FetchedMessage, 0, len(msgs))
	for _, m := range msgs {
		fetched = append(fetched, FetchedMessage{
			Msg:   m,
			Entry: entByMsgID[m.ID],
		})
	}

	return fetched, nil
}

func (uc *Usecase) mangleRawMessage(ctx context.Context, msg *message.Msg) {
	for _, p := range msg.Parts {
		if p.Content != nil && p.Content.Raw {
			p.Content.Type = "application/octet-stream"
			if p.Content.Encoding == "" {
				p.Content.Encoding = "8bit"
			}
		}
	}
}
