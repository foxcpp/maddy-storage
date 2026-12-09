package messageusecase

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

// bufferStoreMessage stores raw bytes as a message tree; test-only, superseded by PrepareMessage*.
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
