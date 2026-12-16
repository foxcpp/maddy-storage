package maddystorage

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent/tracker/postgres"
	recentsqlite "github.com/foxcpp/maddy-storage/internal/domain/folder/recent/tracker/sqlite"
	folderpostgres "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/postgres"
	foldersqlite "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/sqlite"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	metaonlypostgres "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/postgres"
	metaonlysqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher/scan"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	quotausecase "github.com/foxcpp/maddy-storage/internal/domain/quota/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	postgresrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/postgres"
	sqliterepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

func New(components Components, cfg Config) (*Container, error) {
	if err := validateSetup(components, cfg); err != nil {
		return nil, err
	}

	c := &Container{
		Components: &components,
		Cfg:        &cfg,
	}

	switch db := components.DB.(type) {
	case sqlite.DB:
		c.Repos = sqliterepos.New(sqliterepos.ReposConfig{}, db)
		c.recents = recentsqlite.New(db)
		c.watcher = foldersqlite.NewWatcher(foldersqlite.WatcherConfig{
			PollInterval:   time.Second,
			MaxSyncEntries: 10000,
		}, db)
	case postgres.DB:
		c.Repos = postgresrepos.New(postgresrepos.ReposConfig{}, db)
		c.recents = recentpostgres.New(db)
		c.watcher = folderpostgres.NewWatcher(folderpostgres.WatcherConfig{
			PollInterval:   time.Second,
			MaxSyncEntries: 10000,
		}, db)
	default:
		return nil, errors.New("database not supported")
	}

	if components.TempBlobStore == nil {
		components.TempBlobStore = blob.StubStore{}
	}
	if components.MessageBlobStore == nil {
		components.MessageBlobStore = blob.StubStore{}
	}
	if components.Auth == nil {
		components.Auth = StubAuth{}
	}
	codec, err := compress.New(cfg.Compress)
	if err != nil {
		return nil, fmt.Errorf("init part codec: %w", err)
	}
	if components.Searcher == nil {
		components.Searcher, err = defaultSearcher(c.Repos, &components, &cfg, codec)
		if err != nil {
			return nil, err
		}
	}
	if components.Locker == nil {
		components.Locker, err = defaultLocker(c.Repos, &components, &cfg)
		if err != nil {
			return nil, err
		}
	}

	c.searcher = components.Searcher
	c.accounts = accountusecase.NewAccount(
		accountusecase.Cfg{},
		c.Repos,
		components.Auth,
	)
	c.folders = folderusecase.New(
		c.Repos,
		c.searcher,
	)
	c.message, err = messageusecase.New(
		messageusecase.Config{Deduplicate: cfg.Deduplicate, Compress: cfg.Compress, DefaultQuotas: cfg.DefaultQuotas},
		c.Repos,
		c.searcher,
		c.Components.MessageBlobStore,
		c.Components.TempBlobStore,
		c.Components.Locker,
	)
	if err != nil {
		return nil, fmt.Errorf("init message usecase: %w", err)
	}
	c.quota = quotausecase.New(
		quotausecase.Config{Default: cfg.DefaultQuotas},
		c.Repos,
	)

	c.db = components.DB

	return c, nil
}

func validateSetup(components Components, cfg Config) error {
	if components.DB == nil {
		return errors.New("db required")
	}
	if components.MessageBlobStore == nil {
		return errors.New("message blob store required")
	}
	if components.TempBlobStore == nil {
		return errors.New("temp blob store required")
	}
	return nil
}

func defaultSearcher(repos repos.Container, components *Components, cfg *Config, codec *compress.Codec) (searcher.Searcher, error) {
	switch db := components.DB.(type) {
	case sqlite.DB:
		return scan.New(
			scan.Cfg{
				BatchSize:       100,
				MaxMessagesRead: 1000,
			},
			metaonlysqlite.New(db, metaonlysqlite.Cfg{}),
			repos.Message(),
			components.MessageBlobStore,
			codec,
		), nil
	case postgres.DB:
		return scan.New(
			scan.Cfg{
				BatchSize:       100,
				MaxMessagesRead: 1000,
			},
			metaonlypostgres.New(db, metaonlypostgres.Cfg{}),
			repos.Message(),
			components.MessageBlobStore,
			codec,
		), nil
	default:
		return nil, errors.New("no default search implementation for used db")
	}
}

func defaultLocker(repos repos.Container, components *Components, cfg *Config) (locker.Locker, error) {
	switch store := components.MessageBlobStore.(type) {
	case storefs.Dir:
		root, err := filepath.Abs(store.Path())
		if err != nil {
			return nil, err
		}
		locksPath := root + ".locks"

		return flock.New(locksPath)
	case blob.StubStore:
		return memory.New(), nil
	default:
		return nil, errors.New("no default locker implementation for used blob store")
	}
}
