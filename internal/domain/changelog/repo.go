package changelog

import (
	"context"
	"time"
	"uuid"
)

type Repo interface {
	LastAccountTime(ctx context.Context, accountID uuid.UUID) (time.Time, error)
	LastFolderTime(ctx context.Context, accountID uuid.UUID) (time.Time, error)
	LastMessageTime(ctx context.Context, accountID uuid.UUID) (time.Time, error)

	GetAccountChanges(ctx context.Context, accountID uuid.UUID, atGt time.Time, limit int) ([]Entry, error)
	GetFolderChanges(ctx context.Context, folderID uuid.UUID, atGt time.Time, limit int) ([]Entry, error)
	GetMessageChanges(ctx context.Context, msgID uuid.UUID, atGt time.Time, limit int) ([]Entry, error)

	Create(ctx context.Context, entries ...Entry) error
}
