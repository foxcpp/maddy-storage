package repos

import (
	"context"
	"database/sql"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/domain/changelog"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
)

// Repos is the DI container that provides DB repositories to the
// usecase layer.
type Repos interface {
	Account() account.Repo
	Folder() folder.Repo
	IMAPFolder() folder.IMAPRepo
	Message() message.Repo
	ChangeLog() changelog.Repo
	Quota() quota.Repo
}

type TxOptions struct {
	ReadOnly  bool
	Isolation sql.IsolationLevel
}

type HasTx interface {
	Tx(ctx context.Context, opts *TxOptions, f func(context.Context, Repos) error) error
}

// Container is the DI repository container that supports cross-repository
// transactions.
type Container interface {
	Repos
	HasTx
}
