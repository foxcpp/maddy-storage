package messageusecase

import (
	"context"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
)

func (uc *Usecase) Search(
	ctx context.Context, accountID, folderID uuid.UUID,
	cond *searcher.Cond, opts searcher.Opts,
) (searcher.SearchResult, error) {
	if cond == nil {
		cond = &searcher.Cond{}
	}

	cond.FolderIDs = []uuid.UUID{folderID}

	return uc.searcher.Search(ctx, accountID, cond, opts)
}
