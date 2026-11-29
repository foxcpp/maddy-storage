package messageusecase

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"
	"time"
	"uuid"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

var ErrTooManyNestedParts = errors.New("message: too deeply nested multipart")

type memReader struct{ *bytes.Reader }

func (memReader) Close() error { return nil }

type Buffer interface {
	Open(ctx context.Context) (io.ReadCloser, error)
	ReadBytes(ctx context.Context) ([]byte, error)
	Len() int
	Close() error
}

type memoryBuffer struct {
	buf bytes.Buffer
	len int
}

func (b memoryBuffer) Open(ctx context.Context) (io.ReadCloser, error) {
	return memReader{Reader: bytes.NewReader(b.buf.Bytes())}, nil
}

func (b memoryBuffer) ReadBytes(ctx context.Context) ([]byte, error) {
	return b.buf.Bytes(), nil
}

func (b memoryBuffer) Len() int {
	return b.len
}

func (b memoryBuffer) Close() error {
	return nil
}

type storeBuffer struct {
	len      int
	store    blob.Store
	storeKey string
}

func (b storeBuffer) Open(ctx context.Context) (io.ReadCloser, error) {
	return b.store.Open(ctx, b.storeKey)
}

func (b storeBuffer) ReadBytes(ctx context.Context) ([]byte, error) {
	r, err := b.store.Open(ctx, b.storeKey)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func (b storeBuffer) Len() int {
	return b.len
}

func (b storeBuffer) Close() error {
	return b.store.Delete(context.Background(), b.storeKey)
}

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
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.PrepareMessage").End()

	buff, err := uc.tempBuffer(ctx, accountID, size, mime)
	if err != nil {
		return nil, fmt.Errorf("buffer msg: %w", err)
	}
	defer func(buff Buffer) {
		err := buff.Close()
		if err != nil {
			contextlib.Logger(ctx).Error("failed to delete temporary buffer", zap.Error(err))
		}
	}(buff)

	return uc.PrepareMessageBuffered(
		ctx,
		accountID,
		date, flags,
		buff,
	)
}

func (uc *Usecase) PrepareMessageBodyBuffered(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	header textproto.Header, buffer Buffer,
) (*PreparedMessage, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.PrepareMessageBodyBuffered").End()

	msgID := uuid.NewV7()
	log := contextlib.Logger(ctx).With(zap.Stringer("message_id", msgID))
	ctx = contextlib.WithLogger(ctx, log)

	r, err := buffer.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open msg buffer: %w", err)}
	}
	defer r.Close()

	stager := &partStager{Usecase: uc}
	parts, err := stager.storePartsWithParsedHeader(ctx, accountID, msgID, header, bufio.NewReader(r))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("PrepareMessage: %w", err), stager.discard())
	}

	contextlib.Logger(ctx).Info("stored message parts",
		zap.Stringer("msg_id", msgID),
		zap.Int("parts_count", len(parts)),
		zap.Int("size", buffer.Len()),
	)

	return stager.finalize(ctx, &message.NewMsg{
		ID:      msgID,
		Date:    date,
		Flags:   flags,
		Content: &message.ContentData{},
		Parts:   parts,
	})
}

func (uc *Usecase) PrepareMessageBuffered(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	buffer Buffer,
) (*PreparedMessage, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.PrepareMessageBuffered").End()

	msgID := uuid.NewV7()
	log := contextlib.Logger(ctx).With(zap.Stringer("message_id", msgID))
	ctx = contextlib.WithLogger(ctx, log)

	r, err := buffer.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open msg buffer: %w", err)}
	}
	defer r.Close()

	stager := &partStager{Usecase: uc}
	parts, err := stager.storeParts(ctx, accountID, msgID, bufio.NewReader(r))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("PrepareMessage: %w", err), stager.discard())
	}

	contextlib.Logger(ctx).Info("stored message parts",
		zap.Stringer("msg_id", msgID),
		zap.Int("parts_count", len(parts)),
		zap.Int("size", buffer.Len()),
	)

	return stager.finalize(ctx, &message.NewMsg{
		ID:      msgID,
		Date:    date,
		Flags:   flags,
		Content: &message.ContentData{},
		Parts:   parts,
	})
}

func (uc *Usecase) RemoveDanglingParts(ctx context.Context, prepared *PreparedMessage) (err error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.RemoveDanglingParts").End()
	defer func() { err = errors.Join(err, prepared.Close()) }()
	ctx = context.WithoutCancel(ctx)

	log := contextlib.Logger(ctx)

	for _, p := range prepared.Message.Parts {
		log.Debug("deleting nested part",
			zap.Stringer("nested_part_id", p.ID),
			zap.Stringer("nested_part_path", p.Path))

		if derr := uc.deleteNewPart(ctx, &p); derr != nil {
			log.Error("failed to delete new part", zap.Error(derr))
			err = errors.Join(err, derr)
		}
	}

	return err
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

func (uc *Usecase) bufferStoreMessage(ctx context.Context, accountID uuid.UUID, modSeq folder.ModSeq, date time.Time, flags []string, size int64, mime io.Reader) (*message.Msg, error) {
	msgID := uuid.NewV7()
	log := contextlib.Logger(ctx).With(zap.Stringer("message_id", msgID))
	ctx = contextlib.WithLogger(ctx, log)

	buff, err := uc.tempBuffer(ctx, accountID, size, mime)
	if err != nil {
		return nil, fmt.Errorf("buffer msg: %w", err)
	}
	defer func(buff Buffer) {
		err := buff.Close()
		if err != nil {
			log.Error("failed to delete temporary buffer", zap.Error(err))
		}
	}(buff)

	r, err := buff.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open msg buffer: %w", err)}
	}
	defer r.Close()

	bufR := bufio.NewReader(r)
	stager := &partStager{Usecase: uc}
	parts, err := stager.storeParts(ctx, accountID, msgID, bufR)
	if err != nil {
		if discardErr := stager.discard(); discardErr != nil {
			return nil, errors.Join(err, discardErr)
		}
		stager = &partStager{Usecase: uc}
		log.Error("failed to store as message tree, will try storing as raw", zap.Error(err))
		part, err := stager.storeRawPart(ctx, accountID, msgID, buff)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("store raw part: %w", err), stager.discard())
		}
		parts = []message.NewPart{*part}
	}

	prepared, err := stager.finalize(ctx, &message.NewMsg{
		ID:      msgID,
		ModSeq:  modSeq,
		Date:    date,
		Flags:   flags,
		Content: &message.ContentData{},
		Parts:   parts,
	})
	if err != nil {
		return nil, err
	}
	msg, err := message.New(prepared.Message, contextlib.GetAdditionalMeta(ctx))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create message object: %w", err), uc.RemoveDanglingParts(ctx, prepared))
	}

	if err = uc.repos.Message().Create(ctx, *msg); err != nil {
		return nil, errors.Join(err, uc.RemoveDanglingParts(ctx, prepared))
	}

	if err := prepared.Close(); err != nil {
		log.Error("failed to release blob locks after commit", zap.Stringer("account_id", accountID), zap.Error(err))
	}
	return msg, nil
}

func (uc *partStager) storeRawPart(
	ctx context.Context, accountID uuid.UUID,
	msgID uuid.UUID, tempBuf Buffer,
) (part *message.NewPart, err error) {
	var inline []byte
	var blobID string
	var blobSize uint32
	var deduped bool
	if tempBuf.Len() <= uc.cfg.InlineMaxPartSize {
		var err error
		inline, err = tempBuf.ReadBytes(ctx)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: fmt.Errorf("read tempbuf: %v", err)}
		}
		blobSize = uint32(len(inline))
	} else {
		rc, err := tempBuf.Open(ctx)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: fmt.Errorf("open tempbuf: %v", err)}
		}
		defer rc.Close()

		// The raw fallback stores a message that failed MIME tree parsing as one
		// opaque blob. It has no part data to judge a disposition from, so it is
		// never offered to deduplication. eligible=false sets the hasher to nil,
		// so even when the store can rename, storeByRename returns uniqueID
		// unhashed: the name stays private to this write and cleanup can delete
		// it outright, exactly as before the feature existed. A failed write is
		// cleaned up by the service itself, which owns the writer.
		blob, err := uc.storeExternalBlob(ctx, accountID, msgID, msgID, rc, false, false)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: fmt.Errorf("store external part: %v", err)}
		}

		blobID = blob.ExternalID
		blobSize = uint32(blob.Size)
		deduped = blob.Deduped
	}

	return &message.NewPart{
		ID:   msgID,
		Path: message.Path{1},
		Content: &message.ContentPartData{
			ContentSize: blobSize,
		},
		InlineBlob: inline,
		ExternalID: blobID,
		Deduped:    deduped,
	}, nil
}

func (uc *partStager) storePartsWithParsedHeader(
	ctx context.Context, accountID uuid.UUID,
	msgID uuid.UUID, header textproto.Header, bodyReader *bufio.Reader,
) ([]message.NewPart, error) {
	log := contextlib.Logger(ctx)
	log.Debug("reusing root message header", zap.Int("fields_count", header.Len()))

	parts, err := uc.storePartsTree(ctx, accountID, msgID, message.EmptyPath(),
		header, bodyReader, 0, false, false)
	if err != nil {
		return nil, fmt.Errorf("store parts tree: %w", err)
	}

	log.Debug("mime parts saved", zap.Int("parts_count", len(parts)))

	return parts, nil
}

func (uc *partStager) storeParts(ctx context.Context, accountID uuid.UUID, msgID uuid.UUID, reader *bufio.Reader) ([]message.NewPart, error) {
	log := contextlib.Logger(ctx)

	header, err := textproto.ReadHeader(reader)
	if err != nil {
		// TODO: Make it possible to distinguish malformed header errors (upstream issue)
		return nil, fmt.Errorf("read header: %w", err)
	}

	log.Debug("read root message header", zap.Int("fields_count", header.Len()))

	parts, err := uc.storePartsTree(ctx, accountID, msgID, message.EmptyPath(),
		header, reader, 0, false, false)
	if err != nil {
		return nil, fmt.Errorf("store parts tree: %w", err)
	}

	log.Debug("mime parts saved", zap.Int("parts_count", len(parts)))

	return parts, nil
}

func (uc *partStager) storeMessage(ctx context.Context, accountID uuid.UUID, modSeq folder.ModSeq, msgID uuid.UUID, date time.Time, flags []string, reader *bufio.Reader) (msg *message.Msg, err error) {
	log := contextlib.Logger(ctx)

	_, err = uc.storeParts(ctx, accountID, msgID, reader)

	defer func() {
		if derr := uc.discard(); derr != nil {
			log.Error("failed to discard staged parts", zap.Error(derr))
		}
	}()

	return msg, nil
}

type MessageFormatError struct {
	Reason error
}

func (e MessageFormatError) Error() string {
	return e.Reason.Error()
}

func (e MessageFormatError) Unwrap() error {
	return e.Reason
}
