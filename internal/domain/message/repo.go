package message

import (
	"context"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

var ErrNotFound = storeerrors.NotExistsError{Text: "message: no such message"}

type MsgFlags struct {
	ID             uuid.UUID
	Flags          []string
	ModSeq         folder.ModSeq
	PreviousModSeq folder.ModSeq
}

type Repo interface {
	GetByID(ctx context.Context, partial PartialMsgMask, id uuid.UUID) (*Msg, error)
	GetByIDs(ctx context.Context, modSeqGt folder.ModSeq, partial PartialMsgMask, ids ...uuid.UUID) ([]Msg, error)
	Create(ctx context.Context, m ...Msg) error
	DeleteByID(ctx context.Context, id ...uuid.UUID) error

	AddFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe, newModSeq folder.ModSeq) (map[uuid.UUID]MsgFlags, error)
	ReplaceFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe, newModSeq folder.ModSeq) (map[uuid.UUID]MsgFlags, error)
	DeleteFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe, newModSeq folder.ModSeq) (map[uuid.UUID]MsgFlags, error)

	TouchMsgs(ctx context.Context, ids []uuid.UUID, newModSeq folder.ModSeq) error

	DeletableExternalIDs(ctx context.Context, ids []string) ([]string, error)
	DanglingMsgIDs(ctx context.Context, limit int) ([]uuid.UUID, error)
}
