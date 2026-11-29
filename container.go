package maddystorage

import (
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	quotausecase "github.com/foxcpp/maddy-storage/internal/domain/quota/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	storagecli "github.com/foxcpp/maddy-storage/pkg/cli"
	"github.com/foxcpp/maddy-storage/pkg/delivery"
	"github.com/foxcpp/maddy-storage/pkg/imap2"
	"github.com/foxcpp/maddy-storage/pkg/managed"
	"go.uber.org/zap"
)

type Container struct {
	Components *Components
	Cfg        *Config

	searcher searcher.Searcher
	accounts accountusecase.Account
	folders  folderusecase.Folder
	message  messageusecase.Usecase
	quota    *quotausecase.Usecase
	watcher  folder.Watcher
	recents  recent.Tracker

	Repos repos.Container
	db    sqlcommon.DB
}

func (c *Container) CLI() (storagecli.App, error) {
	return storagecli.App{
		Accounts: c.accounts,
		Folders:  c.folders,
		Message:  c.message,
		Quota:    c.quota,

		DB: c.db,
	}, nil
}

func (c *Container) IMAP(logger *zap.Logger, cfg imap2.Config) *imap2.Backend {
	return imap2.New(
		cfg, logger,
		c.accounts, c.folders, c.message, c.quota,
		c.recents, c.watcher,
	)
}

func (c *Container) Delivery(cfg delivery.Config, logger *zap.Logger) *delivery.Container {
	return delivery.NewContainer(
		cfg, logger,
		c.accounts, c.folders,
		c.message,
	)
}

func (c *Container) Manager() *managed.Container {
	return managed.New(&c.accounts, &c.folders, &c.message, c.quota)
}
