package maddystorage

import (
	"context"
	"time"

	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

type Components struct {
	DB DB
	// Searcher answers SEARCH. The default decompresses part bodies using the
	// compression configuration; a caller-supplied searcher must do the same,
	// or SEARCH BODY/HEADER will not match compressed parts.
	Searcher         Searcher
	TempBlobStore    BlobStore
	MessageBlobStore BlobStore
	Locker           Locker
	Auth             Auth
}

type DB = sqlcommon.DB

type SQLiteConfig = sqlite.Cfg

func DefaultSQLiteConfig() SQLiteConfig {
	return SQLiteConfig{
		SlowLogThreshold: time.Second,
	}
}

func NewSQLite(path string, cfg SQLiteConfig) (DB, error) {
	return sqlite.New(path, cfg)
}

// PostgresConfig is the PostgreSQL connection configuration. It aliases
// postgres.Cfg so a caller can hand over the driver's own struct without an
// adapter layer; the dsn argument of NewPostgres is authoritative, and the
// struct's DSN field exists only because the driver's signature has both.
type PostgresConfig = postgres.Cfg

// NewPostgres opens the PostgreSQL backend.
func NewPostgres(dsn string, cfg PostgresConfig) (DB, error) {
	return postgres.New(dsn, cfg)
}

type Searcher = searcher.Searcher

type BlobStore = blob.Store

var ErrBlobNotFound = blob.ErrNotFound

func NewFSStore(path string) (blob.Store, error) {
	return storefs.New(path)
}

type Locker = locker.Locker

func NewFSLocker(path string) (Locker, error) {
	return flock.New(path)
}

type Auth = accountusecase.Auth

type StubAuth struct{}

func (s StubAuth) Login(ctx context.Context, username, password string) (string, error) {
	return "", accountusecase.ErrInvalidCredentials
}

type DummyAuth struct{}

func (d DummyAuth) Login(ctx context.Context, username, password string) (string, error) {
	return username, nil
}
