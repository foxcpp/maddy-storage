package messageusecase

import (
	"context"
	"io"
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

// newPart returns the staged part at path, the way PrependPartInline addresses it.
func newPart(t *testing.T, msg *message.NewMsg, path message.Path) *message.NewPart {
	t.Helper()

	for i := range msg.Parts {
		if msg.Parts[i].Path.Equals(path) {
			return &msg.Parts[i]
		}
	}
	require.FailNow(t, "message has no staged part at the given path")
	return nil
}

// decodeStored returns the plaintext a staged part holds, whether it sits inline
// or in an external blob, so a test can assert on the logical body.
func decodeStored(t *testing.T, uc Usecase, part *message.NewPart) []byte {
	t.Helper()

	stored := append([]byte(nil), part.InlineBlob...)
	if part.ExternalID != "" {
		r, err := uc.blobStore.Open(context.Background(), part.ExternalID)
		require.NoError(t, err)
		defer r.Close()
		read, err := io.ReadAll(r)
		require.NoError(t, err)
		stored = append(stored, read...)
	}

	plain, err := uc.codec.ReadBytes(part.Info, stored)
	require.NoError(t, err)
	return plain
}

func TestPrependPartInlineUncompressed(t *testing.T) {
	preamble := []byte("X-Delivered-To: rcpt@example.com\r\n")

	t.Run("inline part", func(t *testing.T) {
		fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))
		uc, _, acct := initMessageTestUsecaseWithConfig(t, Config{})

		prepared := prepareForPrepend(t, uc, acct, fx.Raw)
		stored := *newPart(t, prepared.Message, message.Path{1})
		require.Empty(t, stored.ExternalID, "path 1 is below the inline threshold")
		originalInline := append([]byte(nil), stored.InlineBlob...)
		originalHeaderSize := stored.Content.HeaderSize
		originalHeaderLines := stored.Content.HeaderLines

		require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.Path{1}, preamble))

		prepended := newPart(t, prepared.Message, message.Path{1})
		require.Equal(t, append(append([]byte(nil), preamble...), originalInline...), prepended.InlineBlob,
			"an uncompressed part keeps today's exact prefix concatenation")
		require.Empty(t, prepended.ExternalID, "the inline part stays inline")
		require.Equal(t, originalHeaderSize+uint32(len(preamble)), prepended.Content.HeaderSize)
		require.Equal(t, originalHeaderLines+int64(strings.Count(string(preamble), "\n")), prepended.Content.HeaderLines)
		require.Equal(t, compress.Info{}, prepended.Info, "a verbatim part records no algorithm")

		reloaded := appendPrepared(t, uc, acct, prepared)
		require.Equal(t, string(preamble)+fx.Parts["1"].Full,
			fetchPartFull(t, uc, reloaded, message.Path{1}))
	})

	t.Run("external part", func(t *testing.T) {
		fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))
		uc, blobs, acct := initMessageTestUsecaseWithConfig(t, Config{})

		prepared := prepareForPrepend(t, uc, acct, fx.Raw)
		stored := *newPart(t, prepared.Message, message.Path{2})
		require.NotEmpty(t, stored.ExternalID, "the 64 KiB attachment is stored externally")
		originalID := stored.ExternalID
		originalSize := stored.Content.HeaderSize

		require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.Path{2}, preamble))

		prepended := newPart(t, prepared.Message, message.Path{2})
		require.Equal(t, originalID, prepended.ExternalID,
			"today's behaviour prefixes the inline half and leaves the blob reference intact")
		require.Equal(t, originalSize+uint32(len(preamble)), prepended.Content.HeaderSize)
		require.Equal(t, preamble, prepended.InlineBlob,
			"the preamble is prepended to an empty inline half")
		require.Equal(t, compress.Info{}, prepended.Info)

		reloaded := appendPrepared(t, uc, acct, prepared)
		require.Equal(t, string(preamble)+fx.Parts["2"].Full,
			fetchPartFull(t, uc, reloaded, message.Path{2}))
		require.Equal(t, originalID, thePart(t, reloaded, message.Path{2}).ExternalBlobID,
			"the external reference survives the commit")
		require.NotEmpty(t, readBlob(t, blobs, originalID), "the blob is still there")
	})
}

func TestPrependPartInlineCompressed(t *testing.T) {
	preamble := []byte("X-Delivered-To: rcpt@example.com\r\n")
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))
	uc, blobs, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})

	prepared := prepareForPrepend(t, uc, acct, fx.Raw)
	root := newPart(t, prepared.Message, message.EmptyPath())
	require.Empty(t, root.ExternalID, "the root part is stored inline")
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, root.Info,
		"precondition: the root part is stored compressed")
	target := newPart(t, prepared.Message, message.Path{1})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, target.Info)
	require.NotEqual(t, fx.Parts["1"].Body, string(target.InlineBlob),
		"precondition: the stored octets are compressed, not plaintext")

	require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.Path{1}, preamble))

	rewritten := newPart(t, prepared.Message, message.Path{1})
	require.Empty(t, rewritten.ExternalID)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, rewritten.Info,
		"the rewritten part records the algorithm the current codec wrote")
	require.NotEqual(t, string(preamble)+fx.Parts["1"].Full, string(rewritten.InlineBlob),
		"the rewritten part is stored compressed again, not as plaintext")
	require.Equal(t, string(preamble)+fx.Parts["1"].Full,
		string(decodeStored(t, uc, rewritten)), "the stored frame decodes to preamble + original")

	reloaded := appendPrepared(t, uc, acct, prepared)
	require.Equal(t, string(preamble)+fx.Parts["1"].Full,
		fetchPartFull(t, uc, reloaded, message.Path{1}))
	reloadedPart := thePart(t, reloaded, message.Path{1})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, reloadedPart.Info)
	require.Empty(t, reloadedPart.ExternalBlobID)
	require.NotEqual(t, fx.Parts["1"].Full, storedPart(t, blobs, reloadedPart),
		"the reloaded part is still compressed")
}

// TestPrependPartInlineReencodesWithCurrentConfig is the stale-Info guard: a part
// written compressed, rewritten by a use case whose compression is disabled,
// must record zero Info and hold plaintext. Keeping the old Info would make the
// next read try to decode plaintext.
func TestPrependPartInlineReencodesWithCurrentConfig(t *testing.T) {
	preamble := []byte("X-Delivered-To: rcpt@example.com\r\n")
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))

	env := newCompressEnv(t)
	zstdUC := env.usecase(Config{Compress: compress.Config{Algorithm: compress.AlgorithmZstd}})
	acct := env.newAccount("prepend_reencode")

	prepared := prepareForPrepend(t, zstdUC, acct, fx.Raw)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd},
		newPart(t, prepared.Message, message.Path{1}).Info,
		"precondition: the part was written compressed")

	disabledUC := env.usecase(Config{})
	require.NoError(t, disabledUC.PrependPartInline(env.ctx, prepared.Message, message.Path{1}, preamble))

	rewritten := newPart(t, prepared.Message, message.Path{1})
	require.Equal(t, compress.Info{}, rewritten.Info,
		"a part rewritten as plaintext must not keep a stale algorithm")
	require.Equal(t, string(preamble)+fx.Parts["1"].Full, string(rewritten.InlineBlob),
		"a disabled codec writes the octets verbatim")

	reloaded := appendPrepared(t, disabledUC, acct, prepared)
	require.Equal(t, compress.Info{}, thePart(t, reloaded, message.Path{1}).Info)
	require.Equal(t, string(preamble)+fx.Parts["1"].Full,
		fetchPartFull(t, disabledUC, reloaded, message.Path{1}),
		"the plaintext rewrite must read back as the plaintext it is")
}

// TestPrependPartInlineCompressedExternal covers the correctness-insurance path:
// a compressed part whose frame spans the inline half and an external blob must
// be read whole, re-encoded whole, and materialized inline. The old blob must
// survive, because sibling recipients may still reference it.
func TestPrependPartInlineCompressedExternal(t *testing.T) {
	preamble := []byte("X-Delivered-To: rcpt@example.com\r\n")
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))
	uc, blobs, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})

	prepared := prepareForPrepend(t, uc, acct, fx.Raw)
	stored := *newPart(t, prepared.Message, message.Path{2})
	require.NotEmpty(t, stored.ExternalID, "the 64 KiB attachment is stored externally")
	originalID := stored.ExternalID
	originalStored := readBlob(t, blobs, originalID)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, stored.Info)

	require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.Path{2}, preamble))

	rewritten := newPart(t, prepared.Message, message.Path{2})
	require.Empty(t, rewritten.ExternalID,
		"one compressed frame cannot span the inline/external boundary, so the part is materialized inline")
	require.False(t, rewritten.Deduped)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, rewritten.Info)
	require.Equal(t, string(preamble)+fx.Parts["2"].Full,
		string(decodeStored(t, uc, rewritten)))

	reloaded := appendPrepared(t, uc, acct, prepared)
	require.Equal(t, string(preamble)+fx.Parts["2"].Full,
		fetchPartFull(t, uc, reloaded, message.Path{2}))
	require.Empty(t, thePart(t, reloaded, message.Path{2}).ExternalBlobID)

	require.Equal(t, originalStored, readBlob(t, blobs, originalID),
		"the old blob is never deleted here: sibling recipients may still reference it")
}

// TestPrependPartInlineReclaimsDroppedBlob covers the external root part: a plain
// non-multipart message whose body exceeds InlineMaxPartSize. Rebuilding the part
// inline drops its blob reference, and that name was never in message_parts, so
// no counter row exists and nothing else can ever see it. The drop must register
// an orphan tombstone, not delete the blob: the same delivery re-reads it for the
// next recipient.
func TestPrependPartInlineReclaimsDroppedBlob(t *testing.T) {
	preamble := []byte("X-Delivered-To: rcpt@example.com\r\n")
	uc, blobs, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})

	body := compressionRandomBytes(t, 64<<10)
	raw := "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: big\r\n" +
		"\r\n" + string(body)

	prepared := prepareForPrepend(t, uc, acct, raw)
	stored := *newPart(t, prepared.Message, message.EmptyPath())
	require.NotEmpty(t, stored.ExternalID,
		"precondition: the root body is above InlineMaxPartSize and stored externally")
	require.Empty(t, stored.InlineBlob, "precondition: nothing of the root is stored inline")
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, stored.Info,
		"precondition: the external root is stored compressed")
	oldID := stored.ExternalID

	require.NoError(t, uc.PrependPartInline(context.Background(), prepared.Message, message.EmptyPath(), preamble))

	rewritten := newPart(t, prepared.Message, message.EmptyPath())
	require.Empty(t, rewritten.ExternalID, "the rebuilt part is materialized inline")
	require.Equal(t, string(preamble)+raw, string(decodeStored(t, uc, rewritten)))

	require.Contains(t, blobs.Blobs, oldID,
		"the dropped blob must survive the rewrite: a later recipient re-reads it")

	// Commit the rewritten message and release the prepared-message blob locks,
	// the way an expunge sweep runs after a delivery settles.
	reloaded := appendPrepared(t, uc, acct, prepared)
	require.NoError(t, prepared.Close())

	require.NoError(t, uc.ReclaimOrphanBlobs(context.Background(), 0))

	require.NotContains(t, blobs.Blobs, oldID,
		"the dropped blob must be registered as an orphan so the sweep can reclaim it")

	require.Equal(t, string(preamble)+raw, fetchPartFull(t, uc, reloaded, message.EmptyPath()),
		"the message still fetches its full body after the old blob is reclaimed")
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
