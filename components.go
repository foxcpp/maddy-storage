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
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

type Components struct {
	DB               DB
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
