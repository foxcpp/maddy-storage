package maddystorage

import (
	"context"

	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	storagecli "github.com/foxcpp/maddy-storage/pkg/cli"
	"github.com/foxcpp/maddy-storage/pkg/delivery"
	"github.com/foxcpp/maddy-storage/pkg/imap2"
	"github.com/foxcpp/maddy-storage/pkg/managed"
	"go.uber.org/zap"
)

var ErrBlobNotFound = blob.ErrNotFound

func NewFS(path string) (blob.Store, error) {
	return storefs.New(path)
}

type Container struct {
	Searcher searcher.Searcher
	Accounts accountusecase.Account
	Folders  folderusecase.Folder
	Message  messageusecase.Usecase
	Watcher  folder.Watcher
	Recents  recent.Tracker

	Repos repos.Container
	db    sqlcommon.DB
}

type StubAuth struct{}

func (s StubAuth) Login(ctx context.Context, username, password string) (string, error) {
	return "", accountusecase.ErrInvalidCredentials
}

type DummyAuth struct{}

func (d DummyAuth) Login(ctx context.Context, username, password string) (string, error) {
	return username, nil
}

func (c Container) CLI() (storagecli.App, error) {
	return storagecli.App{
		Accounts: c.Accounts,
		Folders:  c.Folders,
		Message:  c.Message,

		DB: c.db,
	}, nil
}

func (c Container) IMAP(logger *zap.Logger, cfg imap2.Config) *imap2.Backend {
	return imap2.New(
		cfg, logger,
		c.Accounts, c.Folders, c.Message,
		c.Recents, c.Watcher,
	)
}

func (c Container) Delivery(cfg delivery.Config, logger *zap.Logger) *delivery.Container {
	return delivery.NewContainer(
		cfg, logger,
		c.Accounts, c.Folders,
		c.Message,
	)
}

func (c Container) Manager() *managed.Container {
	return managed.New(&c.Accounts, &c.Folders, &c.Message)
}
