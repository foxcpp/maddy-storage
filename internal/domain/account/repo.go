package account

import (
	"context"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

var (
	ErrNotFound      = storeerrors.NotExistsError{Text: "no such account"}
	ErrAlreadyExists = storeerrors.AlreadyExistsError{Text: "account with name already exists"}
)

type Order int

const (
	OrderID Order = iota + 1
	OrderName
)

type Repo interface {
	GetAll(ctx context.Context, createdAtGt time.Time, order Order) ([]Account, error)
	GetByID(ctx context.Context, id uuid.UUID) (*Account, error)
	GetByName(ctx context.Context, name string) (*Account, error)
	Create(ctx context.Context, account *Account) error
	Delete(ctx context.Context, id uuid.UUID) error
}
