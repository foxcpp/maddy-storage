package messageusecase

import (
	"context"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
)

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
