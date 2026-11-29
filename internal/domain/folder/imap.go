package folder

import (
	"context"
	"strconv"
	"uuid"
)

type ModSeq uint64

func (m ModSeq) String() string {
	return strconv.FormatUint(uint64(m), 10)
}

type IMAPFolder struct {
	ID            uuid.UUID
	UIDNext       uint32
	UIDValidity   uint32
	HighestModSeq ModSeq
}

type IMAPRepo interface {
	CreateIMAPFolders(ctx context.Context, ids ...uuid.UUID) ([]IMAPFolder, error)
	GetIMAPFolder(ctx context.Context, id uuid.UUID) (IMAPFolder, error)
	GetIMAPFolders(ctx context.Context, ids []uuid.UUID) ([]IMAPFolder, error)
	NextUID(ctx context.Context, folderID uuid.UUID, n int) ([]uint32, error)
	LastModSeq(ctx context.Context, accountID uuid.UUID) (ModSeq, error)
	NextModSeq(ctx context.Context, accountID uuid.UUID) (ModSeq, error)
}
