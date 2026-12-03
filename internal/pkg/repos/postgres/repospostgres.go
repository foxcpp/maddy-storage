// Package repospostgres assembles the repository implementations on top of the
// PostgreSQL driver into a repos.Container.
package repospostgres

import (
	"context"
	"database/sql"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountpostgres "github.com/foxcpp/maddy-storage/internal/domain/account/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/domain/changelog"
	changelogpostgres "github.com/foxcpp/maddy-storage/internal/domain/changelog/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderpostgres "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messagepostgres "github.com/foxcpp/maddy-storage/internal/domain/message/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotapostgres "github.com/foxcpp/maddy-storage/internal/domain/quota/repository/postgres"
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
	if s.accounts == nil {
		s.accounts = accountpostgres.New(s.tx)
	}
	return s.accounts
}

func (s postgresTx) Folder() folder.Repo {
	if s.folders == nil {
		s.folders = folderpostgres.NewTx(s.tx)
	}
	return s.folders
}

func (s postgresTx) IMAPFolder() folder.IMAPRepo {
	if s.imapFolders == nil {
		s.imapFolders = folderpostgres.NewIMAP(s.tx)
	}
	return s.imapFolders
}

func (s postgresTx) Message() message.Repo {
	if s.message == nil {
		s.message = messagepostgres.NewTx(s.tx)
	}
	return s.message
}

func (s postgresTx) ChangeLog() changelog.Repo {
	if s.changeLog == nil {
		s.changeLog = changelogpostgres.New(s.tx)
	}
	return s.changeLog
}

func (s postgresTx) Quota() quota.Repo {
	if s.quota == nil {
		s.quota = quotapostgres.NewTx(s.tx)
	}
	return s.quota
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

// New returns a container with the driver attached and every repository
// constructed over it. Account, changelog (Task 8), folder and IMAP folder
// (Task 9), quota (Task 11) and message (Task 12) are all wired; no getter
// returns nil.
func New(_ ReposConfig, db postgres.DB) repos.Container {
	return &Container{
		postgresRepos: postgresRepos{
			accounts:    accountpostgres.New(db),
			folders:     folderpostgres.New(db),
			imapFolders: folderpostgres.NewIMAP(db),
			changeLog:   changelogpostgres.New(db),
			message:     messagepostgres.New(db),
			quota:       quotapostgres.New(db),
		},
		DB: db,
	}
}

// NewDirect assembles a container from already-constructed repositories and a
// driver, mirroring sqliterepos.NewDirect. It exists for callers that build the
// repositories themselves (transactions, tests, custom wiring) and must keep
// the trailing quota parameter: Quota() is part of repos.Repos, and leaving it
// out would produce a container whose Quota() silently returns nil.
func NewDirect(
	db postgres.DB,
	accounts account.Repo,
	folders folder.Repo,
	imapFolders folder.IMAPRepo,
	message message.Repo,
	changeLog changelog.Repo,
	quota quota.Repo,
) repos.Container {
	return &Container{
		postgresRepos: postgresRepos{
			accounts:    accounts,
			folders:     folders,
			imapFolders: imapFolders,
			message:     message,
			changeLog:   changeLog,
			quota:       quota,
		},
		DB: db,
	}
}

var _ repos.Container = (*Container)(nil)

// The container is built on the shared driver interface, so a change to either
// side must surface here rather than at every repository constructor.
var _ sqlcommon.DB = postgres.DB{}
