package main

import (
	"flag"
	"log"
	"net/http"
	"os"

	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/felixge/fgprof"
	maddy_storage "github.com/foxcpp/maddy-storage"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/pkg/imap2"
	"go.uber.org/zap"

	_ "net/http/pprof"
)

func main() {
	var (
		debug       = flag.Bool("debug", false, "enable debug mode")
		addr        = flag.String("listen", "127.0.0.1:143", "addr:port to listen on")
		sqliteDB    = flag.String("sqlite", "", "path to sqlite DB to operate on")
		blobFS      = flag.String("blobfs", "", "path to store message blobs in")
		lockDir     = flag.String("lockdir", "", "path to directory for blob locks (defaults to sibling of blobfs)")
		pprof       = flag.String("pprof", "", "path to pprof server address")
		deduplicate = flag.Bool("deduplicate", false, "store identical external message parts once, keyed by content hash")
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
	}
	comps := maddy_storage.Components{
		Auth: maddy_storage.StubAuth{},
	}
	cfg := maddy_storage.Default()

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

	if *sqliteDB != "" {
		comps.DB, err = sqlite.New(*sqliteDB, maddy_storage.DefaultSQLiteConfig())
		if err != nil {
			logger.Fatal("sqlite init", zap.Error(err))
		}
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
