package maddystorage_test

import (
	"bytes"
	"context"
	"fmt"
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
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/klauspost/compress/zstd"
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

// TestNewWiresCompression pins that Config.Compress reaches the message use
// case: a part created through the container is stored with the configured
// algorithm and reads back as the original octets. The assertion reads the part
// back from the database, so it covers storage as well as what the creation path
// reports in memory.
//
// It does not, and cannot, prove the searcher got the same codec. This test's
// read goes through the use case's own codec, not the container's searcher, and
// Codec.Read dispatches on each part's stored Info rather than the codec's
// config. The searcher's codec is pinned separately by
// TestNewSearcherCodecDecodesDictionaryParts; the IMAP-level proof lives in
// tests/imap2/compress_test.go (TestSearchWithZstdDictionary).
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
		require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, p.Compression,
			"part %v was stored without compression even though Config.Compress selects zstd", p.Path)
	}

	// The wire is only correct if the stored bytes are readable again: a codec
	// on the write side and none on the read side would corrupt every fetch.
	var whole bytes.Buffer
	require.NoError(t, app.Message.WritePart(ctx, &stored[0], message.EmptyPath(), &whole,
		messageusecase.WriteOptions{Specifier: messageusecase.PartDefault}))
	require.Equal(t, raw, whole.String())
}

// TestNewSearcherCodecDecodesDictionaryParts pins the codec New hands to the
// default searcher (new.go:77). That is the one wiring nothing else covers: the
// IMAP suite builds its own searcher in utils.TestServer and never calls New, so
// a mutation that gives defaultSearcher a zero-config codec would otherwise pass
// the whole tree.
//
// A dictionary is required to make the mismatch observable. Codec.Read dispatches
// on the per-part Info and New builds decoders for every algorithm, so a
// zero-config searcher still decodes plain zstd frames. Only a dictionary frame
// fails: the decoder has no way to obtain the referenced dictionary.
func TestNewSearcherCodecDecodesDictionaryParts(t *testing.T) {
	dict := testZstdDictionary(t)

	db, repos := testrepos.New(t)

	cfg := maddystorage.Default()
	cfg.Compress = compress.Config{Algorithm: compress.AlgorithmZstd, ZstdDicts: [][]byte{dict}}

	c, err := maddystorage.New(maddystorage.Components{
		DB:               db,
		TempBlobStore:    storememory.New(),
		MessageBlobStore: storememory.New(),
		Locker:           lockmemory.New(),
	}, cfg)
	require.NoError(t, err)

	ctx := context.Background()
	accounts := accountusecase.NewAccount(accountusecase.Cfg{}, repos, accountusecase.StubAuth{})
	acct, err := accounts.Create(ctx, "dict-search")
	require.NoError(t, err)

	app, err := c.CLI()
	require.NoError(t, err)

	inbox, err := c.Repos.Folder().GetByPath(ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)

	const marker = "dictionary-codec-search-marker"
	raw := "From: a@example.com\r\n" +
		"Subject: t\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"body carrying " + marker + " inside\r\n"

	_, err = app.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)

	res, err := app.Message.Search(ctx, acct.ID, inbox.ID, &searcher.Cond{
		InBodyOnly: []string{marker},
	}, searcher.Opts{ReturnAll: true})
	require.NoError(t, err)
	require.Len(t, res.All, 1,
		"the container searcher must decode dictionary-compressed parts; a zero-config codec would find nothing")
}

// testZstdDictionary trains a dictionary at build time. BuildDict needs real
// mail-like content to train on; a single synthetic line yields "0 literals
// found".
func testZstdDictionary(t *testing.T) []byte {
	t.Helper()

	words := []string{
		"meeting", "report", "invoice", "attachment", "deadline", "project",
		"customer", "shipment", "payment", "reminder", "schedule", "review",
		"budget", "quarter", "department", "proposal", "estimate", "contract",
		"supplier", "delivery", "warehouse", "inventory", "order",
	}

	contents := make([][]byte, 128)
	for i := range contents {
		var b strings.Builder
		fmt.Fprintf(&b, "From: corpus%d@example.com\r\nTo: team%d@example.com\r\nSubject: ", i, i%17)
		for j := 0; j < 8; j++ {
			fmt.Fprintf(&b, "%s ", words[(i*7+j*3)%len(words)])
		}
		b.WriteString("\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
		for j := 0; j < 40; j++ {
			fmt.Fprintf(&b, "%s ", words[(i*11+j)%len(words)])
		}
		b.WriteString("\r\n")
		contents[i] = []byte(b.String())
	}

	hist := make([]byte, 0, 4096)
	for _, c := range contents {
		hist = append(hist, c...)
	}
	if len(hist) > 4096 {
		hist = hist[len(hist)-4096:]
	}

	dict, err := zstd.BuildDict(zstd.BuildDictOptions{ID: 1, Contents: contents, History: hist})
	require.NoError(t, err)
	require.NotEmpty(t, dict)

	return dict
}
