package maddystorage

import (
	"context"
	"time"

	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	stores3 "github.com/foxcpp/maddy-storage/internal/domain/blob/store/s3"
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
var ErrBlobExists = blob.ErrExists
var ErrBlobPublicationUnknown = blob.ErrPublicationUnknown

func NewFSStore(path string) (blob.Store, error) {
	return storefs.New(path)
}

// S3 credential provider names accepted by S3StoreConfig.CredsType.
const (
	S3CredsAccessKey = stores3.CredsTypeAccessKey
	S3CredsFileMinio = stores3.CredsTypeFileMinio
	S3CredsFileAWS   = stores3.CredsTypeFileAWS
	S3CredsIAM       = stores3.CredsTypeIAM
)

// S3StoreConfig configures the opt-in S3 blob store. The bucket must be
// provisioned externally; NewS3Store never creates it.
type S3StoreConfig struct {
	Endpoint  string
	Secure    bool
	Region    string
	Bucket    string
	Prefix    string
	AccessKey string
	SecretKey string
	// CredsType selects the credential provider: S3CredsAccessKey (default when
	// empty), S3CredsFileMinio, S3CredsFileAWS or S3CredsIAM.
	CredsType string
}

// NewS3Store constructs a blob store backed by S3-compatible storage. It does
// not contact the endpoint; objects are published only with conditional writes.
func NewS3Store(cfg S3StoreConfig) (BlobStore, error) {
	return stores3.New(stores3.Config{
		Endpoint:  cfg.Endpoint,
		Secure:    cfg.Secure,
		Region:    cfg.Region,
		Bucket:    cfg.Bucket,
		Prefix:    cfg.Prefix,
		AccessKey: cfg.AccessKey,
		SecretKey: cfg.SecretKey,
		CredsType: cfg.CredsType,
	})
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
