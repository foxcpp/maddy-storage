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
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	metaonlysqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher/scan"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	sqliterepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

type SQLiteConfig struct {
	// LockDir is required and must be shared by all processes using the blob store.
	// It must not be writable by untrusted users.
	LockDir    string
	SQLite     sqlite.Cfg
	Repos      sqliterepos.ReposConfig
	ScanSearch scan.Cfg
	MetaSearch metaonlysqlite.Cfg
	Watcher    foldersqlite.WatcherConfig

	// Deduplicate controls content-addressed storage of external message parts.
	// The zero value means disabled, and it carries no defaults: MinSize 0 and
	// AttachmentsOnly false are meaningful values there, so they cannot double
	// as "unset". Start from DefaultsSQLite, which supplies the documented
	// values (BLAKE2b, 16 KiB, attachments only, the default pepper) with
	// Enabled false, and then set Enabled. When constructing a config by hand,
	// use dedup.DefaultConfig(true) instead: a bare dedup.Config{Enabled: true}
	// gets no defaults. See dedup.Config's doc comment.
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
	// The documented deduplication defaults are carried here with the feature
	// off, so turning it on is a matter of setting Enabled. A config built from
	// this container therefore needs no knowledge of the individual values.
	Deduplicate: dedup.DefaultConfig(false),
}

func NewUsingSQLite(
	cfg SQLiteConfig,
	path string,
	auth accountusecase.Auth,
	blobStore blob.Store,
	tempStore blob.Store,
) (*Container, error) {
	if cfg.LockDir == "" {
		return nil, fmt.Errorf("lock directory is required")
	}
	blobLocker, err := flock.New(cfg.LockDir)
	if err != nil {
		return nil, fmt.Errorf("blob locker: %w", err)
	}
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
		blobLocker,
	)
	if err != nil {
		return nil, fmt.Errorf("message use case: %w", err)
	}

	c.db = db

	return c, nil
}
