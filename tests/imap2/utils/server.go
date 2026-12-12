package utils

import (
	"context"
	"errors"
	"flag"
	"math/rand"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent/tracker/postgres"
	recentsqlcommon "github.com/foxcpp/maddy-storage/internal/domain/folder/recent/tracker/sqlite"
	folderpostgres "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/postgres"
	foldersqlite "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/sqlite"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	metaonlypostgres "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/postgres"
	metaonlysqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher/scan"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotausecase "github.com/foxcpp/maddy-storage/internal/domain/quota/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/pkg/imap2"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
)

var (
	flagIMAPLog = flag.Bool("test.imap-log", false, "Write IMAP commands to test log")
	flagDedup   = flag.Bool("test.deduplication", false,
		"Force content-addressed deduplication of external parts on for every test server the suite builds")
	flagCompress = flag.String("test.compress", compressNone,
		"Compress newly stored message parts: none, zstd or lzw")
)

// compressNone is the -test.compress value that disables compression; it is the
// default and the baseline an explicit utils.Compress option overrides.
const compressNone = "none"

type testAuth struct {
	Creds map[string]string
}

func (t *testAuth) Login(ctx context.Context, username, password string) (string, error) {
	pass, ok := t.Creds[username]
	if !ok {
		return "", imapserver.ErrAuthFailed
	}
	if pass != password {
		return "", imapserver.ErrAuthFailed
	}
	return username, nil
}

type Server struct {
	T testing.TB

	Log *zap.Logger

	Auth     *testAuth
	Accounts accountusecase.Account
	Folders  folderusecase.Folder
	Message  messageusecase.Usecase
	Quota    *quotausecase.Usecase
	Searcher searcher.Searcher

	// Quotas are the account-wide defaults enforced by Message and reported
	// by Quota. Tests change them through WithQuotas.
	Quotas  quota.EffectiveQuota
	Backend *imap2.Backend
	DB      sqlcommon.DB

	// ReposWrap, when set by a TestServerOption, wraps the repository
	// container before any usecase or the IMAP backend is constructed.
	// It is applied to the container returned by TestServer, including
	// repositories created for transactions.
	ReposWrap     func(repos.Container) repos.Container
	blobStoreWrap func(blob.Store) blob.Store
	lockerWrap    func(locker.Locker) locker.Locker

	// BlobStore is the store holding message part blobs. Tests inspect it to see
	// what deduplication published or reclaimed.
	BlobStore *storememory.Store
	// TempBlobStore is the intermediate store deduplication uses when the blob
	// store cannot rename.
	TempBlobStore *storememory.Store

	// dedupConfig is the message use-case deduplication configuration, set by
	// Dedup before the use cases are constructed.
	dedupConfig dedup.Config

	// compressConfig is the message use case and searcher codec configuration,
	// set by Compress before the use cases are constructed.
	compressConfig compress.Config

	server   *imapserver.Server
	listener *trackingListener
	connect  func() net.Conn
}

// Dedup enables or disables content-addressed storage of external parts in the
// message use case, with the documented defaults.
func Dedup(enable bool) TestServerOption {
	return func(s *Server) {
		s.dedupConfig = dedup.DefaultConfig(enable)
	}
}

// DedupForcedByFlag reports whether -test.dedup-enabled is set. Tests that pin
// the harness default must skip under it, since the flag deliberately
// overrides that default for every server the suite builds.
func DedupForcedByFlag() bool { return *flagDedup }

// Compress sets the part compression used by the message use case and the
// searcher, which must agree. A zero value disables compression.
func Compress(cfg compress.Config) TestServerOption {
	return func(s *Server) {
		s.compressConfig = cfg
	}
}

// CompressForcedByFlag reports whether -test.compress is set to anything other
// than none. Tests that pin the uncompressed default must skip under it, since
// the flag deliberately overrides that default for every server the suite
// builds.
func CompressForcedByFlag() bool { return *flagCompress != compressNone }

// compressConfigForFlag maps the -test.compress value to a codec configuration,
// using the same three names as the imapd daemon.
func compressConfigForFlag(t testing.TB, name string) compress.Config {
	t.Helper()

	switch name {
	case compressNone:
		return compress.Config{Algorithm: compress.AlgorithmNone}
	case "zstd":
		return compress.Config{Algorithm: compress.AlgorithmZstd}
	case "lzw":
		return compress.Config{Algorithm: compress.AlgorithmLZW}
	default:
		t.Fatalf("unknown -test.compress value %q: expected none, zstd or lzw", name)
		return compress.Config{}
	}
}

func (s *Server) Run() {
	if s.listener != nil {
		panic("Server.Run cannot be called twice")
	}
	l, connect := TestListener()
	s.listener = trackListener(l)
	s.connect = connect

	go func() {
		if err := s.server.Serve(s.listener); err != nil {
			s.T.Error("Serve failed:", err)
		}
	}()

	s.T.Cleanup(func() {
		s.Close()
	})
}

func (s *Server) RunTCP() (port int) {
	if s.listener != nil {
		panic("Server.Run cannot be called twice")
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.T.Fatal(err)
	}
	port = l.Addr().(*net.TCPAddr).Port

	s.listener = trackListener(l)
	s.connect = func() net.Conn {
		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			s.T.Fatal(err)
		}
		return conn
	}

	s.T.Log("test server listening on 127.0.0.1:" + strconv.Itoa(port))

	go func() {
		if err := s.server.Serve(s.listener); err != nil {
			s.T.Error("Serve failed:", err)
		}
	}()

	s.T.Cleanup(func() {
		s.Close()
	})

	return port
}

func (s *Server) Close() {
	if err := s.server.Close(); err != nil && errors.Is(err, net.ErrClosed) {
		s.T.Log(err)
	}

	// The server closes the connections of all sessions, but the per-connection
	// goroutines finish asynchronously. Wait for them so they cannot log through
	// testing.T after the test is over (and so -race does not report the
	// resulting unsynchronized access).
	if !s.listener.WaitConns(10 * time.Second) {
		s.T.Log("timed out waiting for IMAP connection goroutines to finish")
	}
}

func (s *Server) Account() (username, password string) {
	username = "acct" + strconv.Itoa(len(s.Auth.Creds))
	password = "password"

	s.Auth.Creds[username] = password

	acct, err := s.Accounts.Create(context.Background(), username)
	if err != nil {
		s.T.Fatal(err)
	}
	s.T.Log("account", acct.Name, "id", acct.ID)

	return username, password
}

func (s *Server) Conn() *Conn {
	if s.connect == nil {
		panic("Server.Conn called before Server.Run")
	}

	return TestConn(s.T, s.connect())
}

func (s *Server) Client(handler *UnilateralRecorder) *imapclient.Client {
	c := s.Conn()

	cl := imapclient.New(c.Conn, &imapclient.Options{
		DebugWriter:           TestLogWriter(s.T, strconv.Itoa(int(rand.Int31()))),
		UnilateralDataHandler: handler.Handler(),
	})
	if err := cl.WaitGreeting(); err != nil {
		c.Close()
		s.T.Fatal(err)
	}

	s.T.Cleanup(func() {
		cl.Close()
	})

	return cl
}

type TestServerOption func(*Server)

func BlobStoreWrap(wrap func(blob.Store) blob.Store) TestServerOption {
	return func(s *Server) { s.blobStoreWrap = wrap }
}

func LockerWrap(wrap func(locker.Locker) locker.Locker) TestServerOption {
	return func(s *Server) { s.lockerWrap = wrap }
}

// WithQuotas sets the account-wide quota defaults of the test server.
func WithQuotas(q quota.EffectiveQuota) TestServerOption {
	return func(s *Server) {
		s.Quotas = q
	}
}

func TestServer(t testing.TB, opts ...TestServerOption) *Server {
	tempBlobStore := storememory.New()
	blobStore := storememory.New()

	var (
		repoContainer repos.Container
		recents       recent.Tracker
		watcher       folder.Watcher
		searcher      searcher.Searcher
		db            sqlcommon.DB
	)

	t.Log("db implementation:", testrepos.DBImplementation())
	db, rc := testrepos.New(t)
	repoContainer = rc

	s := &Server{}
	s.Log = zaptest.NewLogger(t)
	s.T = t
	s.DB = db
	s.BlobStore = blobStore
	s.TempBlobStore = tempBlobStore

	s.Auth = &testAuth{
		Creds: map[string]string{},
	}

	// The suite-wide flags set the baseline; an explicit Dedup or Compress
	// option below still wins over them.
	if *flagDedup {
		s.dedupConfig = dedup.DefaultConfig(true)
		s.dedupConfig.MinSize = 0
		s.dedupConfig.AttachmentsOnly = false
	}
	if *flagCompress != compressNone {
		s.compressConfig = compressConfigForFlag(t, *flagCompress)
	}

	// Options are applied before usecases are constructed so that they can
	// intercept repository access (see Server.ReposWrap).
	for _, opt := range opts {
		opt(s)
	}
	if s.ReposWrap != nil {
		repoContainer = s.ReposWrap(repoContainer)
	}

	// One codec configuration feeds both the searcher and the message use case:
	// a server that compresses writes but searches without decoding makes
	// SEARCH BODY silently stop matching.
	codec, err := compress.New(s.compressConfig)
	if err != nil {
		t.Fatalf("create part codec: %v", err)
	}

	// The three dialect-specific pieces are picked by the concrete handle
	// type, mirroring new.go's two arms. A type switch rather than
	// testrepos.DBImplementation() keeps exhaustiveness a compile-time
	// concern in the production path and leaves exactly one string-dispatch
	// idiom (the fixture). postgres.DB satisfies sqlcommon.DB, so db keeps
	// its widened type.
	switch hdb := db.(type) {
	case sqlite.DB:
		recents = recentsqlcommon.New(hdb)
		watcher = foldersqlite.NewWatcher(foldersqlite.WatcherConfig{
			PollInterval:   time.Second,
			MaxSyncEntries: 10000,
		}, hdb)
		searcher = scan.New(scan.Cfg{
			BatchSize: 100,
		}, metaonlysqlite.New(hdb, metaonlysqlite.Cfg{
			MaxResults: 1000,
		}), rc.Message(), blobStore, codec)
	case postgres.DB:
		recents = recentpostgres.New(hdb)
		watcher = folderpostgres.NewWatcher(folderpostgres.WatcherConfig{
			PollInterval:   time.Second,
			MaxSyncEntries: 10000,
		}, hdb)
		searcher = scan.New(scan.Cfg{
			BatchSize: 100,
		}, metaonlypostgres.New(hdb, metaonlypostgres.Cfg{
			MaxResults: 1000,
		}), rc.Message(), blobStore, codec)
	default:
		t.Fatalf("unknown database type %T", db)
	}

	s.Searcher = searcher

	s.Accounts = accountusecase.NewAccount(
		accountusecase.Cfg{},
		repoContainer,
		s.Auth,
	)
	s.Folders = folderusecase.New(
		repoContainer,
		s.Searcher,
	)
	fileLocker, err := flock.New(filepath.Join(t.TempDir(), "locks"))
	if err != nil {
		t.Fatalf("create blob locker: %v", err)
	}
	var blobLocker locker.Locker = fileLocker
	if s.lockerWrap != nil {
		blobLocker = s.lockerWrap(blobLocker)
	}
	var messageBlobs blob.Store = blobStore
	if s.blobStoreWrap != nil {
		messageBlobs = s.blobStoreWrap(messageBlobs)
	}
	s.Quota = quotausecase.New(
		quotausecase.Config{Default: s.Quotas},
		repoContainer,
	)
	msgUC, err := messageusecase.New(
		messageusecase.Config{Deduplicate: s.dedupConfig, Compress: s.compressConfig, DefaultQuotas: s.Quotas},
		repoContainer,
		s.Searcher,
		messageBlobs,
		tempBlobStore,
		blobLocker,
	)
	if err != nil {
		t.Fatalf("create message use case: %v", err)
	}
	s.Message = msgUC

	s.Backend = imap2.New(
		imap2.Config{
			InsecureAuth: true,
			IODump:       *flagIMAPLog,
		}, s.Log, s.Accounts, s.Folders, s.Message, s.Quota,
		recents, watcher,
	)
	s.server = imapserver.New(s.Backend.Options())

	return s
}
