package messageusecase

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/stretchr/testify/require"
)

// prepareForPrepend stages raw through uc and returns the prepared message, ready
// for PrependPartInline and a later AddMessageToFolder, mirroring what delivery
// does between PrepareBody and Commit.
func prepareForPrepend(t *testing.T, uc Usecase, acct *account.Account, raw string) *PreparedMessage {
	t.Helper()

	prepared, err := uc.PrepareMessage(context.Background(), acct.ID, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })
	return prepared
}

// appendPrepared stores prepared in the account's INBOX and returns the message
// reloaded from the database.
func appendPrepared(t *testing.T, uc Usecase, acct *account.Account, prepared *PreparedMessage) *message.Msg {
	t.Helper()

	inbox, err := uc.repos.Folder().GetByPath(context.Background(), acct.ID, folder.FolderINBOX)
	require.NoError(t, err)
	data, err := uc.AddMessageToFolder(context.Background(), acct.ID, prepared.Message, inbox)
	require.NoError(t, err)
	return reloadMessage(t, uc, data.Msg.ID)
}

// newPartAtPath returns the staged part at path, the way PrependPartInline addresses it.
func newPartAtPath(t *testing.T, msg *message.NewMsg, path message.Path) *message.NewPart {
	t.Helper()

	for i := range msg.Parts {
		if msg.Parts[i].Path.Equals(path) {
			return &msg.Parts[i]
		}
	}
	require.FailNow(t, "message has no staged part at the given path")
	return nil
}

func TestPrependPartInlineUncompressed(t *testing.T) {
	preamble := []byte("X-Delivered-To: rcpt@example.com\r\n")

	t.Run("inline part", func(t *testing.T) {
		fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))
		uc, _, acct := initMessageTestUsecaseWithConfig(t, Config{})

		prepared := prepareForPrepend(t, uc, acct, fx.Raw)
		stored := *newPartAtPath(t, prepared.Message, message.Path{1})
		require.Empty(t, stored.ExternalID, "path 1 is below the inline threshold")
		originalInline := append([]byte(nil), stored.InlineBlob...)
		originalHeaderSize := stored.Content.HeaderSize
		originalHeaderLines := stored.Content.HeaderLines

		require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.Path{1}, preamble))

		prepended := newPartAtPath(t, prepared.Message, message.Path{1})
		require.Equal(t, append(append([]byte(nil), preamble...), originalInline...), prepended.InlineBlob,
			"an uncompressed part keeps today's exact prefix concatenation")
		require.Empty(t, prepended.ExternalID, "the inline part stays inline")
		require.Equal(t, originalHeaderSize+uint32(len(preamble)), prepended.Content.HeaderSize)
		require.Equal(t, originalHeaderLines+int64(strings.Count(string(preamble), "\n")), prepended.Content.HeaderLines)
		require.Equal(t, compress.Info{}, prepended.Compression, "a verbatim part records no algorithm")

		reloaded := appendPrepared(t, uc, acct, prepared)
		require.Equal(t, string(preamble)+fx.Parts["1"].Full,
			fetchPartFull(t, uc, reloaded, message.Path{1}))
	})

	t.Run("external part", func(t *testing.T) {
		fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))
		uc, blobs, acct := initMessageTestUsecaseWithConfig(t, Config{})

		prepared := prepareForPrepend(t, uc, acct, fx.Raw)
		stored := *newPartAtPath(t, prepared.Message, message.Path{2})
		require.NotEmpty(t, stored.ExternalID, "the 64 KiB attachment is stored externally")
		originalID := stored.ExternalID
		originalSize := stored.Content.HeaderSize

		require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.Path{2}, preamble))

		prepended := newPartAtPath(t, prepared.Message, message.Path{2})
		require.Equal(t, originalID, prepended.ExternalID,
			"today's behaviour prefixes the inline half and leaves the blob reference intact")
		require.Equal(t, originalSize+uint32(len(preamble)), prepended.Content.HeaderSize)
		require.Equal(t, preamble, prepended.InlineBlob,
			"the preamble is prepended to an empty inline half")
		require.Equal(t, compress.Info{}, prepended.Compression)

		reloaded := appendPrepared(t, uc, acct, prepared)
		require.Equal(t, string(preamble)+fx.Parts["2"].Full,
			fetchPartFull(t, uc, reloaded, message.Path{2}))
		require.Equal(t, originalID, thePart(t, reloaded, message.Path{2}).ExternalBlobID,
			"the external reference survives the commit")
		require.NotEmpty(t, readExternalBlob(t, blobs, originalID), "the blob is still there")
	})
}

func TestPrependPartInlineCompressed(t *testing.T) {
	preamble := []byte("X-Delivered-To: rcpt@example.com\r\n")
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))
	uc, blobs, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})

	prepared := prepareForPrepend(t, uc, acct, fx.Raw)

	require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.Path{1}, preamble))

	reloaded := appendPrepared(t, uc, acct, prepared)
	require.Equal(t, string(preamble)+fx.Parts["1"].Full,
		fetchPartFull(t, uc, reloaded, message.Path{1}))
	reloadedPart := thePart(t, reloaded, message.Path{1})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, reloadedPart.Compression)
	require.Empty(t, reloadedPart.ExternalBlobID)
	require.NotEqual(t, fx.Parts["1"].Full, readStoredPart(t, blobs, reloadedPart),
		"the reloaded part is still compressed")
}

func TestPrependPartInlineNoContent(t *testing.T) {
	uc, _, _ := initMessageTestUsecaseWithConfig(t, Config{})

	msg := &message.NewMsg{
		ID: uuid.NewV7(),
		Parts: []message.NewPart{{
			ID:         uuid.NewV7(),
			Path:       message.EmptyPath(),
			Content:    nil,
			InlineBlob: []byte("body"),
		}},
	}

	err := uc.PrependPartInline(context.Background(), msg, message.EmptyPath(), []byte("x"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "no content data")
	require.Nil(t, msg.Parts[0].Content, "the part must be left untouched")
	require.Equal(t, []byte("body"), msg.Parts[0].InlineBlob)
}

func TestPrependPartInlineMissingPath(t *testing.T) {
	fx := compressionFixtureWith(t, nil)
	uc, _, acct := initMessageTestUsecaseWithConfig(t, Config{})
	prepared := prepareForPrepend(t, uc, acct, fx.Raw)

	err := uc.PrependPartInline(context.Background(), prepared.Message, message.Path{9, 9}, []byte("x"))
	require.Error(t, err, "a missing path is a programming error and must not be ignored")
	require.Contains(t, err.Error(), "9.9")
}
