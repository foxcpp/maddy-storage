package maddystorage_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	maddystorage "github.com/foxcpp/maddy-storage"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
)

// TestNewWiresBackend builds a Container over the backend selected with
// -test.db. It is the one test that exercises both the repository-container arm
// and the searcher/watcher/recents arm of New at once.
func TestNewWiresBackend(t *testing.T) {
	db, _ := testrepos.New(t)

	c, err := maddystorage.New(maddystorage.Components{
		DB:               db,
		TempBlobStore:    storememory.New(),
		MessageBlobStore: storememory.New(),
		Locker:           lockmemory.New(),
	}, maddystorage.Default())
	require.NoError(t, err)

	require.NotNil(t, c.Repos)
	require.NotNil(t, c.Repos.Account())
	require.NotNil(t, c.Repos.Quota())
}

// TestDefaultDisablesCompression guards that the zero Config keeps the feature
// off: a default deployment must not start compressing parts after an upgrade.
func TestDefaultDisablesCompression(t *testing.T) {
	require.Equal(t, compress.AlgorithmNone, maddystorage.Default().Compress.Algorithm)
}

// TestNewWiresCompression pins the composition of Config.Compress into the
// message use case. Without it the daemon flag and the library field are inert:
// the searcher decodes nothing, no write is compressed, and every other test
// still passes. The assertion reads the part back from the database, so it
// covers storage as well as what the creation path reports in memory.
func TestNewWiresCompression(t *testing.T) {
	db, repos := testrepos.New(t)

	cfg := maddystorage.Default()
	cfg.Compress = compress.Config{Algorithm: compress.AlgorithmZstd}

	c, err := maddystorage.New(maddystorage.Components{
		DB:               db,
		TempBlobStore:    storememory.New(),
		MessageBlobStore: storememory.New(),
		Locker:           lockmemory.New(),
	}, cfg)
	require.NoError(t, err)

	ctx := context.Background()
	accounts := accountusecase.NewAccount(accountusecase.Cfg{}, repos, accountusecase.StubAuth{})
	acct, err := accounts.Create(ctx, "compressed")
	require.NoError(t, err)

	app, err := c.CLI()
	require.NoError(t, err)

	const raw = "From: a@example.com\r\n" +
		"Subject: t\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello compressed body"

	created, err := app.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)

	stored, err := app.Message.FetchByIDs(ctx, []uuid.UUID{created.Msg.ID}, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.NotEmpty(t, stored[0].Parts)
	for _, p := range stored[0].Parts {
		require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, p.Info,
			"part %v was stored without compression even though Config.Compress selects zstd", p.Path)
	}

	// The wire is only correct if the stored bytes are readable again: a codec
	// on the write side and none on the read side would corrupt every fetch.
	var whole bytes.Buffer
	require.NoError(t, app.Message.WritePart(ctx, &stored[0], message.EmptyPath(), &whole,
		messageusecase.WriteOptions{Specifier: messageusecase.PartDefault}))
	require.Equal(t, raw, whole.String())
}
