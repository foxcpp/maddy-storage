package messageusecase

import (
	"context"
	"fmt"
	"io"
	"runtime/trace"
	"time"
	"uuid"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"go.uber.org/zap"
)

func (uc *Usecase) CreateMessage(
	ctx context.Context,
	accountID uuid.UUID, folderPath string,
	date time.Time, flags []string,
	size int64, mime io.Reader,
) (*CreateData, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.CreateMessage").End()

	newMsg, err := uc.PrepareMessage(ctx, accountID, date, flags, size, mime)
	if err != nil {
		return nil, fmt.Errorf("prepare message: %w", err)
	}

	targetFolder, err := uc.repos.Folder().GetByPath(ctx, accountID, folderPath)
	if err != nil {
		if derr := uc.RemoveDanglingParts(ctx, newMsg); derr != nil {
			contextlib.Logger(ctx).Error("RemoveDanglingParts failed", zap.Error(derr))
		}
		return nil, fmt.Errorf("get folder by path %v: %w", folderPath, err)
	}

	createData, err := uc.AddMessageToFolder(ctx, accountID, newMsg.Message, targetFolder)
	if err != nil {
		if derr := uc.RemoveDanglingParts(ctx, newMsg); derr != nil {
			contextlib.Logger(ctx).Error("RemoveDanglingParts failed", zap.Error(derr))
		}
		return nil, fmt.Errorf("add message to folder: %w", err)
	}

	if err := newMsg.Close(); err != nil {
		contextlib.Logger(ctx).Error("failed to release blob locks after commit",
			zap.Stringer("message_id", newMsg.Message.ID), zap.Stringer("account_id", accountID), zap.Error(err))
	}
	return createData, nil
}

// PrepareMessage saves parts without saving the message or initializing ModSeq.
// The caller must release the guard after committing the message, or call
// RemoveDanglingParts on failure. accountID generates temporary identifiers;
// the resulting parts can be saved for multiple accounts.
func (uc *Usecase) PrepareMessage(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	size int64, mime io.Reader,
) (*PreparedMessage, error) {
	return uc.stager.PrepareMessage(ctx, accountID, date, flags, size, mime)
}

func (uc *Usecase) PrepareMessageBodyBuffered(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	header textproto.Header, buffer Buffer,
) (*PreparedMessage, error) {
	return uc.stager.PrepareMessageBodyBuffered(ctx, accountID, date, flags, header, buffer)
}

func (uc *Usecase) PrepareMessageBuffered(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	buffer Buffer,
) (*PreparedMessage, error) {
	return uc.stager.PrepareMessageBuffered(ctx, accountID, date, flags, buffer)
}

func (uc *Usecase) RemoveDanglingParts(ctx context.Context, prepared *PreparedMessage) (err error) {
	return uc.stager.RemoveDanglingParts(ctx, prepared)
}

func (uc *Usecase) AddMessageToFolder(
	ctx context.Context,
	accountID uuid.UUID,
	newMsg *message.NewMsg,
	targetFolder *folder.Folder,
) (*CreateData, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.AddMessageToFolder").End()

	imapFolder, err := uc.repos.IMAPFolder().GetIMAPFolder(ctx, targetFolder.ID)
	if err != nil {
		return nil, fmt.Errorf("get imap folder by id %v: %w", targetFolder.ID, err)
	}

	data := &CreateData{
		Folder: targetFolder,
		IMAP:   &imapFolder,
	}

	err = uc.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		// Ordering matters to prevent deadlocks!

		// 1. ModSeq
		modSeq, err := repos.IMAPFolder().NextModSeq(ctx, accountID)
		if err != nil {
			return fmt.Errorf("modseq: %w", err)
		}
		newMsg.ModSeq = modSeq

		msg, err := message.New(newMsg, contextlib.GetAdditionalMeta(ctx))
		if err != nil {
			return fmt.Errorf("create message object: %v", err)
		}

		// 2. Quota. The reservation and the insert below must share this
		// transaction, or a failure leaves usage charged for a message that
		// was never stored.
		overrides, err := repos.Quota().GetAccountQuota(ctx, accountID)
		if err != nil {
			return fmt.Errorf("get account quota: %w", err)
		}
		eff := overrides.Effective(uc.cfg.DefaultQuotas)
		if eff.MaxMessageSize != 0 && msg.TotalSize > eff.MaxMessageSize {
			return fmt.Errorf("message size %d exceeds limit %d: %w",
				msg.TotalSize, eff.MaxMessageSize, ErrMessageTooLarge)
		}
		ok, err := repos.Quota().TryAddUsage(ctx, accountID,
			quota.UsageDelta{MessagesCount: 1, StorageBytes: uint64(msg.TotalSize)},
			uc.cfg.DefaultQuotas)
		if err != nil {
			return fmt.Errorf("add quota usage: %w", err)
		}
		if !ok {
			return fmt.Errorf("account message count or storage limit exceeded: %w", ErrQuotaExceeded)
		}

		// 3. NextUID
		uids, err := repos.IMAPFolder().NextUID(ctx, targetFolder.ID, 1)
		if err != nil {
			return fmt.Errorf("nextuid: %w", err)
		}

		entry := folder.NewEntry(targetFolder.ID, msg.ID, uids[0], msg.ModSeq, time.Now())

		// 4. Message.Create
		if err = repos.Message().Create(ctx, *msg); err != nil {
			return err
		}

		// 5. CreateEntry
		if err := repos.Folder().CreateEntry(ctx, entry); err != nil {
			return fmt.Errorf("create folder entry: %w", err)
		}

		contextlib.Logger(ctx).Info("added message to folder",
			zap.Stringer("folder_id", targetFolder.ID), zap.Stringer("msg_id", msg.ID),
			zap.Uint32("imap_uid", entry.IMAPUID), zap.Uint32("size", msg.TotalSize))

		data.Entry = &entry
		data.Msg = msg
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("tx: %w", err)
	}

	return data, nil
}
