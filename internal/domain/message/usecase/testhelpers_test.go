package messageusecase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

// sizedReader reports a known length to the stager, which picks the memory or
// temp-store buffer from it. strings.Reader exposes Len anyway; this keeps the
// helper's explicit size authoritative for any reader.
type sizedReader struct {
	io.Reader
	n int64
}

func (r sizedReader) Len() int { return int(r.n) }

// bufferStoreMessage stores raw bytes as a message tree; test-only, superseded by PrepareMessage*.
func (uc *Usecase) bufferStoreMessage(ctx context.Context, accountID uuid.UUID, modSeq folder.ModSeq, date time.Time, flags []string, size int64, mime io.Reader) (*message.Msg, error) {
	prepared, err := uc.stager.RawMessage(ctx, accountID, sizedReader{Reader: mime, n: size})
	if err != nil {
		return nil, err
	}
	prepared.Message.ModSeq = modSeq
	prepared.Message.Date = date
	prepared.Message.Flags = flags

	log := contextlib.Logger(ctx).With(zap.Stringer("message_id", prepared.Message.ID))

	msg, err := message.New(prepared.Message, contextlib.GetAdditionalMeta(ctx))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create message object: %w", err), uc.RemoveDanglingParts(ctx, prepared))
	}

	if err = uc.repos.Message().Create(ctx, *msg); err != nil {
		return nil, errors.Join(err, uc.RemoveDanglingParts(ctx, prepared))
	}

	if err := prepared.Close(); err != nil {
		log.Error("failed to release blob locks after commit",
			zap.Stringer("account_id", accountID), zap.Error(err))
	}
	return msg, nil
}
