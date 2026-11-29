package sqliterepos

import (
	"context"
	"database/sql"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountsqlite "github.com/foxcpp/maddy-storage/internal/domain/account/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/changelog"
	changelogsqlite "github.com/foxcpp/maddy-storage/internal/domain/changelog/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	foldersqlite "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messagesqlite "github.com/foxcpp/maddy-storage/internal/domain/message/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotasqlite "github.com/foxcpp/maddy-storage/internal/domain/quota/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

type ReposConfig struct{}

type sqliteRepos struct {
	accounts    account.Repo
	folders     folder.Repo
	imapFolders folder.IMAPRepo
	message     message.Repo
	changeLog   changelog.Repo
	quota       quota.Repo
}

type sqliteTx struct {
	sqliteRepos
	tx sqlcommon.Tx
}

func (s sqliteTx) Account() account.Repo {
	if s.accounts == nil {
		s.accounts = accountsqlite.New(s.tx)
	}
	return s.accounts
}

func (s sqliteTx) Folder() folder.Repo {
	if s.folders == nil {
		s.folders = foldersqlite.NewTx(s.tx)
	}
	return s.folders
}

func (s sqliteTx) IMAPFolder() folder.IMAPRepo {
	if s.imapFolders == nil {
		s.imapFolders = foldersqlite.NewIMAP(s.tx)
	}
	return s.imapFolders
}

func (s sqliteTx) Message() message.Repo {
	if s.message == nil {
		s.message = messagesqlite.NewTx(s.tx)
	}
	return s.message
}

func (s sqliteTx) ChangeLog() changelog.Repo {
	if s.changeLog == nil {
		s.changeLog = changelogsqlite.New(s.tx)
	}
	return s.changeLog
}

func (s sqliteTx) Quota() quota.Repo {
	if s.quota == nil {
		s.quota = quotasqlite.NewTx(s.tx)
	}
	return s.quota
}

type Container struct {
	sqliteRepos

	DB sqlite.DB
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
		return f(ctx, sqliteTx{tx: tx})
	})
}

func New(_ ReposConfig, db sqlite.DB) repos.Container {
	return &Container{
		sqliteRepos: sqliteRepos{
			accounts:    accountsqlite.New(db),
			folders:     foldersqlite.New(db),
			imapFolders: foldersqlite.NewIMAP(db),
			message:     messagesqlite.New(db),
			changeLog:   changelogsqlite.New(db),
			quota:       quotasqlite.New(db),
		},
		DB: db,
	}
}

func NewDirect(
	db sqlite.DB,
	accounts account.Repo,
	folders folder.Repo,
	imapFolders folder.IMAPRepo,
	message message.Repo,
	changeLog changelog.Repo,
	quota quota.Repo,
) repos.Container {
	return &Container{
		sqliteRepos: sqliteRepos{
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
