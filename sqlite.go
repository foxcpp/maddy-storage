package maddystorage

import (
	"fmt"
	"time"

	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	recentsqlcommon "github.com/foxcpp/maddy-storage/internal/domain/folder/recent/sqlite"
	foldersqlite "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/sqlite"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	metaonlysqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher/scan"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	sqliterepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

type SQLiteConfig struct {
	SQLite     sqlite.Cfg
	Repos      sqliterepos.ReposConfig
	ScanSearch scan.Cfg
	MetaSearch metaonlysqlite.Cfg
	Watcher    foldersqlite.WatcherConfig

	// Deduplicate controls content-addressed storage of external message parts.
	// The zero value, which DefaultsSQLite uses, disables it.
	Deduplicate dedup.Config
}

var DefaultsSQLite = SQLiteConfig{
	SQLite: sqlite.Cfg{
		SlowLogThreshold: time.Second,
		// MMapSizeMB, CacheSizeMB and OptimizePeriod are left at their zero
		// values, which resolve to the tuned defaults documented on sqlite.Cfg.
	},
	ScanSearch: scan.Cfg{
		BatchSize: 100,
	},
	MetaSearch: metaonlysqlite.Cfg{
		MaxResults: 100,
	},
	Watcher: foldersqlite.WatcherConfig{
		PollInterval:   time.Second,
		MaxSyncEntries: 10000,
	},
}

func NewUsingSQLite(
	cfg SQLiteConfig,
	path string,
	auth accountusecase.Auth,
	blobStore blob.Store,
	tempStore blob.Store,
) (*Container, error) {
	c := &Container{}

	db, err := sqlite.New(path, cfg.SQLite)
	if err != nil {
		return nil, err
	}

	c.Repos = sqliterepos.New(cfg.Repos, db)

	c.Recents = recentsqlcommon.New(db)
	c.Watcher = foldersqlite.NewWatcher(cfg.Watcher, db)

	c.Searcher = scan.New(
		cfg.ScanSearch,
		metaonlysqlite.New(db, cfg.MetaSearch),
		c.Repos.Message(),
		blobStore,
	)
	c.Accounts = accountusecase.NewAccount(
		accountusecase.Cfg{},
		c.Repos,
		auth,
	)
	c.Folders = folderusecase.New(
		c.Repos,
		c.Searcher,
	)
	c.Message, err = messageusecase.New(
		messageusecase.Config{Deduplicate: cfg.Deduplicate},
		c.Repos,
		c.Searcher,
		blobStore,
		tempStore,
	)
	if err != nil {
		return nil, fmt.Errorf("message use case: %w", err)
	}

	c.db = db

	return c, nil
}
