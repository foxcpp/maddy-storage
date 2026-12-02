package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/felixge/fgprof"
	maddy_storage "github.com/foxcpp/maddy-storage"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/foxcpp/maddy-storage/pkg/imap2"
	"go.uber.org/zap"

	_ "net/http/pprof"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:143", "addr:port to listen on")
	sqliteDB := flag.String("sqlite", "", "path to sqlite DB to operate on")
	blobFS := flag.String("blobfs", "", "path to store message blobs in")
	lockDir := flag.String("lockdir", "", "path to directory for blob locks (defaults to sibling of blobfs)")
	pprof := flag.String("pprof", "", "path to pprof server address")
	deduplicate := flag.Bool("deduplicate", false,
		"store identical external message parts once, keyed by content hash "+
			"(blake2b, 16 KiB minimum, attachments only, pepper \"MADDY-STORAGE\")")
	flag.Parse()

	if *pprof != "" {
		http.Handle("/debug/fgprof", fgprof.Handler())
		go func() {
			log.Println(http.ListenAndServe(*pprof, nil))
		}()
	}

	logger, err := zap.NewDevelopment()
	if err != nil {
		fmt.Println(err)
		os.Exit(2)
	}

	var container *maddy_storage.Container

	tempBlobStore, err := storefs.New(os.TempDir())
	if err != nil {
		fmt.Println(err)
		os.Exit(2)
	}
	var blobStore blob.Store
	if *blobFS != "" {
		var err error
		blobStore, err = storefs.New(*blobFS)
		if err != nil {
			fmt.Println(err)
			os.Exit(2)
		}
	} else {
		fmt.Fprint(os.Stderr, "No blob storage provided")
		os.Exit(2)
	}

	if *sqliteDB != "" {
		cfg := maddy_storage.DefaultsSQLite
		cfg.LockDir, err = flock.ResolveDirectory(*lockDir, *blobFS)
		if err != nil {
			logger.Fatal("failed to resolve lock directory", zap.Error(err))
		}
		if *deduplicate {
			// DefaultsSQLite already carries the documented values.
			cfg.Deduplicate.Enabled = true
			cfg.Deduplicate.AttachmentsOnly = false
			cfg.Deduplicate.MinSize = 0
		}

		container, err = maddy_storage.NewUsingSQLite(
			cfg,
			*sqliteDB,
			maddy_storage.DummyAuth{},
			blobStore,
			tempBlobStore)
		if err != nil {
			logger.Fatal("failed to init db", zap.Error(err))
		}
	} else {
		fmt.Fprint(os.Stderr, "No DB storage provided")
		os.Exit(2)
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
