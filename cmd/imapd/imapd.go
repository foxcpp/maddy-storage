package main

import (
	"flag"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/felixge/fgprof"
	maddy_storage "github.com/foxcpp/maddy-storage"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/pkg/imap2"
	"go.uber.org/zap"

	_ "net/http/pprof"
)

func main() {
	var (
		debug        = flag.Bool("debug", false, "enable debug mode")
		addr         = flag.String("listen", "127.0.0.1:143", "addr:port to listen on")
		sqliteDB     = flag.String("sqlite", "", "path to sqlite DB to operate on")
		postgresDSN  = flag.String("postgres", "", "PostgreSQL DSN to operate on")
		blobFS       = flag.String("blobfs", "", "path to store message blobs in")
		lockDir      = flag.String("lockdir", "", "path to directory for blob locks (defaults to sibling of blobfs)")
		pprof        = flag.String("pprof", "", "path to pprof server address")
		deduplicate  = flag.Bool("deduplicate", false, "store identical external message parts once, keyed by content hash")
		compressFlag = flag.String("compress", "none", "compress newly stored message parts: none, zstd or lzw")
	)
	flag.Parse()

	if *pprof != "" {
		http.Handle("/debug/fgprof", fgprof.Handler())
		go func() {
			log.Println(http.ListenAndServe(*pprof, nil))
		}()
	}

	logger := zap.L()
	if *debug {
		dev, err := zap.NewDevelopment()
		if err != nil {
			logger.Fatal("debug log init", zap.Error(err))
		}
		zap.ReplaceGlobals(dev)
		logger = dev
	} else {
		prod, err := zap.NewProduction()
		if err != nil {
			logger.Fatal("log init", zap.Error(err))
		}
		zap.ReplaceGlobals(prod)
		logger = prod
	}

	comps := maddy_storage.Components{
		Auth: maddy_storage.DummyAuth{},
	}
	cfg := maddy_storage.Default()

	// Resolved before any backend work so a bad flag fails immediately, and
	// before maddy_storage.New so an invalid configuration aborts startup
	// through its error return rather than being discovered on first delivery.
	switch *compressFlag {
	case "none":
		cfg.Compress.Algorithm = compress.AlgorithmNone
	case "zstd":
		cfg.Compress.Algorithm = compress.AlgorithmZstd
	case "lzw":
		cfg.Compress.Algorithm = compress.AlgorithmLZW
	default:
		log.Fatalf("unknown -compress value %q: expected none, zstd or lzw", *compressFlag)
	}

	var err error

	comps.TempBlobStore, err = storefs.New(os.TempDir())
	if err != nil {
		logger.Fatal("temp blob store init", zap.Error(err))
	}

	if *blobFS != "" {
		comps.MessageBlobStore, err = storefs.New(*blobFS)
		if err != nil {
			logger.Fatal("blob store init", zap.Error(err))
		}
	} else {
		comps.MessageBlobStore = blob.StubStore{}
	}

	if *lockDir != "" {
		comps.Locker, err = flock.New(*lockDir)
		if err != nil {
			logger.Fatal("flock init", zap.Error(err))
		}
	}

	if *sqliteDB != "" && *postgresDSN != "" {
		log.Fatal("specify either -sqlite or -postgres, not both")
	}

	switch {
	case *postgresDSN != "":
		comps.DB, err = maddy_storage.NewPostgres(*postgresDSN, maddy_storage.PostgresConfig{
			SlowLogThreshold: time.Second,
		})
		if err != nil {
			logger.Fatal("postgres init", zap.Error(err))
		}
	case *sqliteDB != "":
		comps.DB, err = maddy_storage.NewSQLite(*sqliteDB, maddy_storage.DefaultSQLiteConfig())
		if err != nil {
			logger.Fatal("sqlite init", zap.Error(err))
		}
	default:
		log.Fatal("one of -sqlite or -postgres is required")
	}

	if *deduplicate {
		cfg.Deduplicate.Enabled = true
	}

	container, err := maddy_storage.New(comps, cfg)
	if err != nil {
		logger.Fatal("New failed", zap.Error(err))
	}

	backend := container.IMAP(logger, imap2.Config{
		ConnLogLevel: zap.DebugLevel,
		IODump:       false,
		TLS:          nil,
		InsecureAuth: true,
	})

	srv := imapserver.New(backend.Options())
	defer srv.Close()

	logger.Info("listening for incoming connections", zap.String("addr", *addr))
	if err := srv.ListenAndServe(*addr); err != nil {
		logger.Fatal("failed to listen", zap.Error(err))
	}
}
