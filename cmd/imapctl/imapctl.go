package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"

	maddy_storage "github.com/foxcpp/maddy-storage"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	storagecli "github.com/foxcpp/maddy-storage/pkg/cli"
	"github.com/urfave/cli/v2"
	"go.uber.org/zap"
)

func storageInit(c *cli.Context) (storagecli.App, error) {
	logger := zap.L()
	if c.IsSet("debug") {
		dev, err := zap.NewDevelopment()
		if err != nil {
			return storagecli.App{}, err
		}
		zap.ReplaceGlobals(dev)
		logger = dev
	}
	c.Context = contextlib.WithLogger(c.Context, logger)

	comps := maddy_storage.Components{
		Auth: maddy_storage.StubAuth{},
	}
	cfg := maddy_storage.Default()

	var err error

	comps.TempBlobStore, err = storefs.New(os.TempDir())
	if err != nil {
		return storagecli.App{}, err
	}

	if c.IsSet("blobfs") {
		comps.MessageBlobStore, err = storefs.New(c.Path("blobfs"))
		if err != nil {
			return storagecli.App{}, err
		}
	} else {
		comps.MessageBlobStore = blob.StubStore{}
	}

	if c.IsSet("lockdir") {
		comps.Locker, err = flock.New(c.Path("lockdir"))
		if err != nil {
			return storagecli.App{}, err
		}
	}

	if c.IsSet("sqlite") {
		comps.DB, err = sqlite.New(c.Path("sqlite"), maddy_storage.DefaultSQLiteConfig())
		if err != nil {
			return storagecli.App{}, err
		}
	} else {
		return storagecli.App{}, cli.Exit("Missing DB path", 2)
	}

	container, err := maddy_storage.New(comps, cfg)
	if err != nil {
		return storagecli.App{}, err
	}

	return container.CLI()
}

func main() {
	app := cli.NewApp()
	app.Name = "maddy-storage CLI management utility"
	app.ExitErrHandler = func(cCtx *cli.Context, err error) {
		cli.HandleExitCoder(err)
		if err != nil {
			if _, ok := errors.AsType[storeerrors.InternalError](err); ok {
				fmt.Println("Internal error:", err)
			} else {
				fmt.Println(err)
			}
			os.Exit(1)
		}
	}
	app.Flags = []cli.Flag{
		&cli.BoolFlag{
			Name:  "debug",
			Usage: "Enable debug logging",
		},
		&cli.StringFlag{
			Name:      "sqlite",
			TakesFile: true,
			Usage:     "Path to the sqlite3 database file",
		},
		&cli.StringFlag{
			Name:  "blobfs",
			Usage: "Path to the directory to use to store messages",
		},
		&cli.StringFlag{
			Name:  "lockdir",
			Usage: "Path to the directory for blob locks",
		},
	}
	app.Authors = []*cli.Author{
		{
			Name:  "Maddy Mail Server maintainers & contributors",
			Email: "~foxcpp/maddy@lists.sr.ht",
		},
	}

	info, ok := debug.ReadBuildInfo()
	if ok {
		app.Version = info.Main.Version
	}

	app.Commands = storagecli.BuildCommands(storageInit)

	logCfg := zap.NewProductionConfig()
	logCfg.Encoding = "console"
	logCfg.Level = zap.NewAtomicLevelAt(zap.InfoLevel)
	log, err := logCfg.Build()
	if err != nil {
		panic(err)
	}
	ctx := contextlib.WithLogger(context.Background(), log)

	if err := app.RunContext(ctx, os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}
