package main

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
	"go.uber.org/zap"
)

func TestStorageInitLockDirectory(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "cache")
	t.Setenv("XDG_CACHE_HOME", cache)
	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		blobRoot string
		lockDir  string
		want     string
	}{
		{name: "metadata only", want: filepath.Join(cacheDir, "maddy-storage", "blob-locks")},
		{name: "blob sibling", blobRoot: filepath.Join(root, "blobs"), want: filepath.Join(root, "blobs.locks")},
		{name: "override", blobRoot: filepath.Join(root, "other"), lockDir: filepath.Join(root, "custom"), want: filepath.Join(root, "custom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			flags.String("sqlite", "", "")
			flags.String("blobfs", "", "")
			flags.String("lockdir", "", "")
			require.NoError(t, flags.Set("sqlite", filepath.Join(t.TempDir(), "db")))
			if tc.blobRoot != "" {
				require.NoError(t, flags.Set("blobfs", tc.blobRoot))
			}
			if tc.lockDir != "" {
				require.NoError(t, flags.Set("lockdir", tc.lockDir))
			}
			ctx := cli.NewContext(cli.NewApp(), flags, nil)
			app, err := storageInit(ctx)
			require.NoError(t, err)
			info, err := os.Stat(tc.want)
			require.NoError(t, err)
			require.True(t, info.IsDir())

			goCtx := contextlib.WithLogger(context.Background(), zap.NewNop())
			require.NoError(t, app.DB.MigrationsUp(goCtx))
			_, err = app.Accounts.Create(goCtx, "metadata@example.test")
			require.NoError(t, err)
		})
	}
}
