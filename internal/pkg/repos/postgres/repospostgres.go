// Package repospostgres assembles the repository implementations on top of the
// PostgreSQL driver into a repos.Container.
package repospostgres

import (
	"context"
	"database/sql"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/domain/changelog"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
)

type ReposConfig struct{}

type postgresRepos struct {
	accounts    account.Repo
	folders     folder.Repo
	imapFolders folder.IMAPRepo
	message     message.Repo
	changeLog   changelog.Repo
	quota       quota.Repo
}

type postgresTx struct {
	postgresRepos
	tx sqlcommon.Tx
}

func (s postgresTx) Account() account.Repo {
	// TODO(task 8)
	return nil
}

func (s postgresTx) Folder() folder.Repo {
	// TODO(task 9)
	return nil
}

func (s postgresTx) IMAPFolder() folder.IMAPRepo {
	// TODO(task 9)
	return nil
}

func (s postgresTx) Message() message.Repo {
	// TODO(task 12)
	return nil
}

func (s postgresTx) ChangeLog() changelog.Repo {
	// TODO(task 8)
	return nil
}

func (s postgresTx) Quota() quota.Repo {
	// TODO(task 11)
	return nil
}

type Container struct {
	postgresRepos

	DB postgres.DB
}

func (s Container) Account() account.Repo {
	return s.accounts
}

func (s Container) Folder() folder.Repo {
	return s.folders
}

func (s Container) IMAPFolder() folder.IMAPRepo {
	return s.imapFolders
}

func (s Container) Message() message.Repo {
	return s.message
}

func (s Container) ChangeLog() changelog.Repo {
	return s.changeLog
}

func (s Container) Quota() quota.Repo { return s.quota }

func (s Container) Tx(ctx context.Context, opts *repos.TxOptions, f func(context.Context, repos.Repos) error) error {
	isolation := sql.LevelReadCommitted
	if opts != nil && opts.Isolation != 0 {
		isolation = opts.Isolation
	}
	readOnly := opts != nil && opts.ReadOnly

	return s.DB.TxIsolation(ctx, readOnly, isolation, func(tx sqlcommon.Tx) error {
		return f(ctx, postgresTx{tx: tx})
	})
}

// New returns a container with the driver attached. The domain fields are
// populated by the tasks that port each domain: 8 (account, changelog),
// 9 (folder, IMAP folder), 11 (quota) and 12 (message). Until then the
// accessors return nil, which keeps the package compiling and lets callers be
// switched over one domain at a time.
func New(_ ReposConfig, db postgres.DB) repos.Container {
	return &Container{
		DB: db,
	}
}

var _ repos.Container = (*Container)(nil)

// The container is built on the shared driver interface, so a change to either
// side must surface here rather than at every repository constructor.
var _ sqlcommon.DB = postgres.DB{}
