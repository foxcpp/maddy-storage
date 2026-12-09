package messageusecase

import (
	"context"
	"io"
	"time"
	"uuid"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
)

// This file holds the use case methods that no longer do any work of their own:
// each one is a one-line delegation to the body or flags service that owns the
// logic. They stay on *Usecase so the facade keeps its previous surface.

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

// PrependPartInline inserts preamble in front of a part's logical body and
// rewrites the part in place.
func (uc *Usecase) PrependPartInline(ctx context.Context, msg *message.NewMsg, path message.Path, preamble []byte) error {
	return uc.stager.PrependPartInline(ctx, msg, path, preamble)
}

func (uc *Usecase) PartSize(
	ctx context.Context,
	msg *message.Msg, path message.Path,
	opts WriteOptions,
) (uint32, error) {
	return uc.renderer.PartSize(ctx, msg, path, opts)
}

func (uc *Usecase) WritePart(
	ctx context.Context,
	msg *message.Msg, path message.Path, to io.Writer,
	opts WriteOptions,
) error {
	return uc.renderer.WritePart(ctx, msg, path, to, opts)
}

// ReclaimOrphanBlobs removes deduplicated blobs published by writes that never
// produced a part row. gracePeriod is how long a tombstone must have existed
// before it is eligible; it matches the retention CleanDeleted already uses.
//
// See body.BlobGC.ReclaimOrphanBlobs for the full contract.
func (uc *Usecase) ReclaimOrphanBlobs(ctx context.Context, gracePeriod time.Duration) error {
	return uc.gc.ReclaimOrphanBlobs(ctx, gracePeriod)
}

func (uc *Usecase) AddFlagsByIDs(
	ctx context.Context, accountID uuid.UUID, ids []uuid.UUID,
	flags []string,
) error {
	return uc.flagOps.AddFlagsByIDs(ctx, accountID, ids, flags)
}

func (uc *Usecase) SetFlagsByIDs(
	ctx context.Context, accountID uuid.UUID, ids []uuid.UUID,
	flags []string,
) error {
	return uc.flagOps.SetFlagsByIDs(ctx, accountID, ids, flags)
}

func (uc *Usecase) DeleteFlagsByIDs(
	ctx context.Context, accountID uuid.UUID, ids []uuid.UUID,
	flags []string,
) error {
	return uc.flagOps.DeleteFlagsByIDs(ctx, accountID, ids, flags)
}

func (uc *Usecase) AddFlags(
	ctx context.Context, accountID, folderID uuid.UUID, numIDs folder.Range,
	flags []string, modSeqLe *folder.ModSeq, returnSeq bool,
) (FlagChangeResult, error) {
	return uc.flagOps.AddFlags(ctx, accountID, folderID, numIDs, flags, modSeqLe, returnSeq)
}

func (uc *Usecase) SetFlags(
	ctx context.Context, accountID, folderID uuid.UUID, numIDs folder.Range,
	flags []string, modSeqLe *folder.ModSeq, returnSeq bool,
) (FlagChangeResult, error) {
	return uc.flagOps.SetFlags(ctx, accountID, folderID, numIDs, flags, modSeqLe, returnSeq)
}

func (uc *Usecase) DeleteFlags(
	ctx context.Context, accountID, folderID uuid.UUID, numIDs folder.Range,
	flags []string, modSeqLe *folder.ModSeq, returnSeq bool,
) (FlagChangeResult, error) {
	return uc.flagOps.DeleteFlags(ctx, accountID, folderID, numIDs, flags, modSeqLe, returnSeq)
}
