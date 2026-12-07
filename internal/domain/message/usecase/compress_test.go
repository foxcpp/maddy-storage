package messageusecase

import (
	"bytes"
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	sqlitetable "github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	ps "github.com/go-jet/jet/v2/postgres"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// compressionFixture is one message with four parts: a multipart root header,
// an inline text body, a 64 KiB incompressible attachment and a nested
// message/rfc822 part. Parts is keyed by path string and holds the exact octets
// the part occupies in the message, so every fetched part can be compared
// against what was appended.
type compressionFixture struct {
	Raw   string
	Parts map[string]compressionPart
}

type compressionPart struct {
	Full string // serialized MIME/RFC822 header, blank line, body
	Body string // body only
}

// compressionFixtureWith builds the fixture whose attachment body is att.
func compressionFixtureWith(t *testing.T, att []byte) compressionFixture {
	t.Helper()

	rootHeader := "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n"
	textHeader := "Content-Type: text/plain\r\n\r\n"
	textBody := "hello round trip"
	attHeader := "Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=a.bin\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n"
	nestedHeader := "Content-Type: message/rfc822\r\n" +
		"\r\n" +
		"From: inner@example.com\r\n" +
		"Subject: inner\r\n" +
		"\r\n"
	nestedBody := "inner body"

	raw := rootHeader +
		"--xyz\r\n" + textHeader + textBody + "\r\n" +
		"--xyz\r\n" + attHeader + string(att) + "\r\n" +
		"--xyz\r\n" + nestedHeader + nestedBody + "\r\n" +
		"--xyz--\r\n"

	return compressionFixture{
		Raw: raw,
		Parts: map[string]compressionPart{
			// The whole message is the root part's octets. A multipart body is
			// re-serialized by the writer, so only its full form is asserted.
			"":  {Full: raw},
			"1": {Full: textHeader + textBody, Body: textBody},
			"2": {Full: attHeader + string(att), Body: string(att)},
			"3": {Full: nestedHeader + nestedBody, Body: nestedBody},
		},
	}
}

// compressionRandomBytes returns n cryptographically random octets, which no
// compressor can shrink.
func compressionRandomBytes(t *testing.T, n int) []byte {
	t.Helper()

	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return b
}

// compressEnv is one set of stores plus a searcher, so a test can build several
// use cases over the same database and blob store with different configurations.
type compressEnv struct {
	t         *testing.T
	ctx       context.Context
	db        sqlcommon.DB
	container repos.Container
	searcher  searcher.Searcher
	blobs     *storememory.Store
	temp      *storememory.Store
	locker    *lockmemory.Locker
	accounts  accountusecase.Account
}

func newCompressEnv(t *testing.T) *compressEnv {
	t.Helper()

	db, container := testrepos.New(t)
	return &compressEnv{
		t:         t,
		ctx:       contextlib.WithLogger(context.Background(), zaptest.NewLogger(t)),
		db:        db,
		container: container,
		searcher:  newSearcher(db),
		blobs:     storememory.New(),
		temp:      storememory.New(),
		locker:    lockmemory.New(),
		accounts:  accountusecase.NewAccount(accountusecase.Cfg{}, container, accountusecase.StubAuth{}),
	}
}

func (e *compressEnv) usecase(cfg Config) Usecase {
	e.t.Helper()

	uc, err := New(cfg, e.container, e.searcher, e.blobs, e.temp, e.locker)
	require.NoError(e.t, err)
	return uc
}

func (e *compressEnv) newAccount(name string) *account.Account {
	e.t.Helper()

	acct, err := e.accounts.Create(e.ctx, name)
	require.NoError(e.t, err)
	return acct
}

// fetchPartFull renders a part the way a client reads it back, header and body.
func fetchPartFull(t *testing.T, uc Usecase, msg *message.Msg, path message.Path) string {
	t.Helper()

	var out bytes.Buffer
	err := uc.WritePart(context.Background(), msg, path, &out, WriteOptions{
		Specifier: PartMIME | PartHeader | PartBody,
	})
	require.NoError(t, err)
	return out.String()
}

// fetchPartBody renders a part's body only, dropping every header level.
func fetchPartBody(t *testing.T, uc Usecase, msg *message.Msg, path message.Path) string {
	t.Helper()

	var out bytes.Buffer
	err := uc.WritePart(context.Background(), msg, path, &out, WriteOptions{Specifier: PartBody})
	require.NoError(t, err)
	return out.String()
}

// storedPart returns the octets of a part as they are stored, without decoding,
// so a test can prove compression actually happened.
func storedPart(t *testing.T, blobs *storememory.Store, part *message.Part) string {
	t.Helper()

	if part.Inline != nil {
		return string(part.Inline)
	}
	return readBlob(t, blobs, part.ExternalBlobID)
}

// setPartCompressInfo rewrites one message_parts.compress_info row directly,
// which lets a test simulate data written by a different configuration.
func setPartCompressInfo(t *testing.T, ctx context.Context, db sqlcommon.DB, partID uuid.UUID, info string) {
	t.Helper()

	if backendIsPostgres() {
		_, err := db.Exec(ctx, table.MessageParts.UPDATE().
			SET(table.MessageParts.CompressInfo.SET(ps.Bytea([]byte(info)))).
			WHERE(table.MessageParts.ID.EQ(postgres.UUID(partID))))
		require.NoError(t, err)
		return
	}

	_, err := db.Exec(ctx, sqlitetable.MessageParts.UPDATE().
		SET(sqlitetable.MessageParts.CompressInfo.SET(j.Blob([]byte(info)))).
		WHERE(sqlitetable.MessageParts.ID.EQ(sqlite.ULID(partID))))
	require.NoError(t, err)
}

// storeCompressionFixture stores fx into INBOX through uc and reloads it.
func storeCompressionFixture(t *testing.T, uc Usecase, accountID uuid.UUID, fx compressionFixture) *message.Msg {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	data, err := uc.CreateMessage(ctx, accountID, "INBOX", time.Now(), nil,
		int64(len(fx.Raw)), strings.NewReader(fx.Raw))
	require.NoError(t, err)
	return reloadMessage(t, uc, data.Msg.ID)
}

func TestCompressionRoundTrip(t *testing.T) {
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))

	for name, alg := range map[string]compress.Algorithm{
		"none": compress.AlgorithmNone,
		"zstd": compress.AlgorithmZstd,
		"lzw":  compress.AlgorithmLZW,
	} {
		t.Run(name, func(t *testing.T) {
			uc, _, acct := initMessageTestUsecaseWithConfig(t, Config{
				Compress: compress.Config{Algorithm: alg},
			})

			// Reload so nothing asserted comes from the in-memory creation path.
			reloaded := storeCompressionFixture(t, uc, acct.ID, fx)
			require.Len(t, reloaded.Parts, len(fx.Parts))

			for _, p := range reloaded.Parts {
				want, ok := fx.Parts[p.Path.String()]
				require.True(t, ok, "unexpected part path %v", p.Path)
				require.Equal(t, want.Full, fetchPartFull(t, uc, reloaded, p.Path),
					"part %v octets changed by the round trip", p.Path)
				if want.Body != "" {
					require.Equal(t, want.Body, fetchPartBody(t, uc, reloaded, p.Path),
						"part %v body changed by the round trip", p.Path)
				}
			}

			// The whole message must come back byte for byte as well.
			var whole bytes.Buffer
			require.NoError(t, uc.WritePart(context.Background(), reloaded, message.EmptyPath(), &whole, WriteOptions{
				Specifier: PartHeader | PartBody,
			}))
			require.Equal(t, fx.Raw, whole.String())
		})
	}
}

func TestCompressionKeepsReportedSizes(t *testing.T) {
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))

	plainUC, _, plainAcct := initMessageTestUsecaseWithConfig(t, Config{})
	zstdUC, _, zstdAcct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	plain := storeCompressionFixture(t, plainUC, plainAcct.ID, fx)
	zstd := storeCompressionFixture(t, zstdUC, zstdAcct.ID, fx)

	require.Len(t, zstd.Parts, len(plain.Parts))
	for i := range plain.Parts {
		p, z := plain.Parts[i], zstd.Parts[i]
		require.Equal(t, p.Path, z.Path)
		require.Equal(t, p.Content.ContentSize, z.Content.ContentSize,
			"part %v content size must be the same", p.Path)
		require.Equal(t, p.Content.ContentLines, z.Content.ContentLines,
			"part %v content lines must be the same", p.Path)
		require.Equal(t, p.Content.HeaderSize, z.Content.HeaderSize,
			"part %v header size must be the same", p.Path)
		require.Equal(t, p.Content.HeaderLines, z.Content.HeaderLines,
			"part %v header lines must be the same", p.Path)
		require.Equal(t, p.Content.MultipartLines, z.Content.MultipartLines,
			"part %v multipart lines must be the same", p.Path)
		require.Equal(t, p.TotalSize(), z.TotalSize(), "part %v total size must be the same", p.Path)
		require.Equal(t, p.TotalLines(), z.TotalLines(), "part %v total lines must be the same", p.Path)

		// PartSize is what the IMAP layer answers a partial fetch with, and it
		// can be computed without decoding only if no size changed.
		opts := WriteOptions{Specifier: PartMIME | PartHeader | PartBody}
		plainSize, err := plainUC.PartSize(ctx, plain, p.Path, opts)
		require.NoError(t, err)
		zstdSize, err := zstdUC.PartSize(ctx, zstd, p.Path, opts)
		require.NoError(t, err)
		require.Equal(t, plainSize, zstdSize, "part %v PartSize must be the same", p.Path)
	}

	require.Equal(t, plain.TotalSize, zstd.TotalSize, "message total size must be the same")

	plainUsage, err := plainUC.repos.Quota().GetUsage(ctx, plainAcct.ID)
	require.NoError(t, err)
	zstdUsage, err := zstdUC.repos.Quota().GetUsage(ctx, zstdAcct.ID)
	require.NoError(t, err)
	require.Equal(t, plainUsage.MessagesCount, zstdUsage.MessagesCount)
	require.Equal(t, plainUsage.StorageBytes, zstdUsage.StorageBytes,
		"compression must not change quota accounting")
	require.Equal(t, uint64(zstd.TotalSize), zstdUsage.StorageBytes)
}

func TestCompressionRecordsInfo(t *testing.T) {
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))

	zstdUC, _, zstdAcct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})
	plainUC, _, plainAcct := initMessageTestUsecaseWithConfig(t, Config{})

	zstdLoaded := storeCompressionFixture(t, zstdUC, zstdAcct.ID, fx)

	root := thePart(t, zstdLoaded, message.EmptyPath())
	attachment := thePart(t, zstdLoaded, message.Path{2})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, root.Info,
		"the multipart root must record the algorithm it was stored with")
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, attachment.Info,
		"the attachment must record the algorithm it was stored with")
	// Every part of this message has a non-empty body, so every part is stored
	// compressed.
	for _, p := range zstdLoaded.Parts {
		require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, p.Info,
			"part %v must record the algorithm", p.Path)
	}

	plainLoaded := storeCompressionFixture(t, plainUC, plainAcct.ID, fx)

	require.Equal(t, compress.Info{}, thePart(t, plainLoaded, message.EmptyPath()).Info,
		"with compression disabled the root must record none")
	require.Equal(t, compress.Info{}, thePart(t, plainLoaded, message.Path{2}).Info,
		"with compression disabled the attachment must record none")
}

// TestCompressionSkipsEmptyBody pins both emptiness guards: the early io.EOF
// return in storePartBlob and encodeInline's own guard, so a future refactor
// that drops either fails loudly.
//
// A zero-length stored body is not reachable through the MIME tree storer: even
// a part with no fields stores its "\r\n" header terminator, and the root part
// of a header-only message stores its header. The raw fallback is the only
// caller that can hand storePartBlob an empty reader (a zero-byte message whose
// header read fails), so the guard is asserted there and through encodeInline.
func TestCompressionSkipsEmptyBody(t *testing.T) {
	uc, blobStore, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	// The raw fallback with an empty body must not hand anything to the codec.
	stager := &partStager{Usecase: &uc}
	part, err := stager.storeRawPart(ctx, acct.ID, uuid.NewV7(), memoryBuffer{})
	require.NoError(t, err)
	require.Equal(t, compress.Info{}, part.Info, "an empty body must record no algorithm")
	require.NotNil(t, part.InlineBlob, "an empty body is stored as a non-nil empty slice")
	require.Empty(t, part.InlineBlob)

	// encodeInline's contract directly: an empty input is never compressed, and
	// a non-empty one is, so the guard is a real branch.
	encoded, info, err := stager.encodeInline(nil)
	require.NoError(t, err)
	require.Empty(t, encoded)
	require.Equal(t, compress.Info{}, info)

	encoded, info, err = stager.encodeInline([]byte("hello"))
	require.NoError(t, err)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, info)
	require.NotEqual(t, []byte("hello"), encoded)

	// storeExternalBlob is unreachable from production with an empty reader:
	// storePartBlob intercepts io.EOF and short reads and keeps those bodies
	// inline, so the external branch always sees at least InlineMaxPartSize
	// bytes. The test drives the helper directly to pin what it does anyway.
	//
	// The streaming codec still emits a frame for an empty body (13 bytes for
	// zstd), so the record must name the algorithm those bytes were written
	// with. Claiming Info{} would serve the frame itself as content.
	empty, err := stager.storeExternalBlob(ctx, acct.ID, uuid.NewV7(), uuid.NewV7(),
		bytes.NewReader(nil), false, false)
	require.NoError(t, err)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, empty.Info,
		"the bytes stored for an empty body are a frame, so Info must name the codec")
	require.Zero(t, empty.Size)

	// Round-trip the stored octets: the frame must decode back to an empty body
	// through the same path a reader uses, which fails if Info does not describe
	// what was written.
	require.Len(t, stager.pending, 1)
	_, err = stager.pending[0].stage.Publish(ctx)
	require.NoError(t, err)
	stored := readBlob(t, blobStore, empty.ExternalID)
	require.NotEmpty(t, stored, "the codec writes a frame even for an empty body")
	decoded, err := uc.codec.ReadBytes(empty.Info, []byte(stored))
	require.NoError(t, err)
	require.Empty(t, decoded, "the stored frame must decode back to the empty body")

	// A part that does have a body — even one that is just a header terminator —
	// is compressed, so the guard above is not skipping everything.
	fx := compressionFixtureWith(t, nil)
	msg := storeCompressionFixture(t, uc, acct.ID, fx)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd},
		thePart(t, msg, message.Path{2}).Info)
	require.Equal(t, fx.Parts["2"].Full, fetchPartFull(t, uc, msg, message.Path{2}))
}

// TestCompressionRootRFC822IsRecorded covers the top-level message/rfc822
// literal in storeRFC822's !isMIMEPart branch. Every other fixture puts
// message/rfc822 inside a multipart, which routes to storeRFC822InMIME instead;
// deleting the Info line from this literal would otherwise go unnoticed.
func TestCompressionRootRFC822IsRecorded(t *testing.T) {
	uc, _, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	// No multipart wrapper: the top-level Content-Type is message/rfc822, so
	// storePartsTree sends the root straight to storeRFC822 with isMIMEPart
	// false. The inner message has its own header and body.
	outerHeader := "From: outer@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: wrapped\r\n" +
		"Content-Type: message/rfc822\r\n" +
		"\r\n"
	innerHeader := "From: inner@example.com\r\n" +
		"Subject: inner\r\n" +
		"\r\n"
	innerBody := "inner body"
	raw := outerHeader + innerHeader + innerBody

	msg, err := uc.bufferStoreMessage(ctx, acct.ID, 0, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)

	reloaded := reloadMessage(t, uc, msg.ID)
	root := thePart(t, reloaded, message.EmptyPath())
	require.False(t, root.Content.IsMIMEPart,
		"precondition: the root went through the non-MIME rfc822 branch")
	require.Equal(t, "message/rfc822", root.Content.Type)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, root.Info,
		"the root rfc822 part must record the algorithm it was stored with")

	// A wrong Info is a decode failure, not merely a metadata difference: the
	// fetch has to reproduce the stored octets through the codec.
	require.Equal(t, raw, fetchPartFull(t, uc, reloaded, message.EmptyPath()),
		"the root rfc822 part must fetch back as the appended octets")
	require.Equal(t, innerHeader+innerBody, fetchPartFull(t, uc, reloaded, message.Path{1}),
		"the nested message must fetch back unchanged")
}

func TestCompressionRawFallback(t *testing.T) {
	uc, _, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	// No headers at all, so parsing fails, and larger than the inline threshold
	// so the fallback stores it externally. The embedded blank line makes the
	// raw part fetchable as header+body.
	raw := "garbage without headers\r\n\r\n" + strings.Repeat("g", 20000)
	require.Greater(t, len(raw), defaultInlineMaxPartSize)

	msg, err := uc.bufferStoreMessage(ctx, acct.ID, 0, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)

	reloaded := reloadMessage(t, uc, msg.ID)
	require.Len(t, reloaded.Parts, 1, "the raw fallback stores exactly one part")
	part := reloaded.Parts[0]
	require.Equal(t, message.Path{1}, part.Path)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Info,
		"the raw part must be compressed like any other part")
	require.Equal(t, uint32(len(raw)), part.Content.ContentSize,
		"the raw part reports the uncompressed size")
	require.Equal(t, raw, fetchPartFull(t, uc, reloaded, part.Path),
		"the raw part must fetch back as the appended octets")
}

func TestCompressionIncompressibleGrowsStorage(t *testing.T) {
	// 64 KiB of random octets: nothing can compress them, and zstd adds a frame
	// header, so the stored blob must be larger than the plaintext.
	att := compressionRandomBytes(t, 64<<10)
	fx := compressionFixtureWith(t, att)

	uc, blobs, acct := initMessageTestUsecaseWithConfig(t, Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})

	reloaded := storeCompressionFixture(t, uc, acct.ID, fx)

	part := thePart(t, reloaded, message.Path{2})
	require.NotEmpty(t, part.ExternalBlobID, "the 64 KiB attachment is stored externally")
	require.Equal(t, uint32(64<<10), part.Content.ContentSize,
		"the reported content size is the plaintext size, not the blob size")
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Info)

	stored := readBlob(t, blobs, part.ExternalBlobID)
	require.Greater(t, len(stored), int(part.Content.HeaderSize+part.Content.ContentSize),
		"incompressible content stored compressed must be larger than its plaintext")
	require.Equal(t, fx.Parts["2"].Full, fetchPartFull(t, uc, reloaded, message.Path{2}))
}

// TestDecompressionIgnoresCurrentConfig is the spec's "decompression depends only
// on the stored Info": a use case with compression disabled must still decode
// what another use case wrote compressed.
func TestDecompressionIgnoresCurrentConfig(t *testing.T) {
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))

	env := newCompressEnv(t)
	zstdUC := env.usecase(Config{Compress: compress.Config{Algorithm: compress.AlgorithmZstd}})
	acct := env.newAccount("decompress_config")

	stored := storeCompressionFixture(t, zstdUC, acct.ID, fx)
	part := thePart(t, stored, message.Path{2})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Info,
		"precondition: the part was stored compressed")

	// The stored bytes must differ from the plaintext, or the assertion below
	// would pass for a use case that never decoded anything.
	require.NotEqual(t, fx.Parts["2"].Full, storedPart(t, env.blobs, part),
		"precondition: the stored octets are compressed, not plaintext")
	require.Empty(t, part.Inline, "the attachment is stored externally")

	disabledUC := env.usecase(Config{})
	disabled := reloadMessage(t, disabledUC, stored.ID)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd},
		thePart(t, disabled, message.Path{2}).Info,
		"the stored Info must survive a configuration change")
	require.Equal(t, fx.Parts["2"].Full, fetchPartFull(t, disabledUC, disabled, message.Path{2}),
		"a disabled codec must still decode what it reads")
}

// TestDecompressionFailureIsAnError pins that a part whose stored Info does not
// describe its bytes fails the read instead of returning garbage or the raw
// stored octets.
func TestDecompressionFailureIsAnError(t *testing.T) {
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))

	env := newCompressEnv(t)
	uc := env.usecase(Config{Compress: compress.Config{Algorithm: compress.AlgorithmZstd}})
	acct := env.newAccount("decompress_failure")

	stored := storeCompressionFixture(t, uc, acct.ID, fx)
	part := thePart(t, stored, message.Path{2})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Info)

	// Claim the bytes are LZW while they are zstd frames. The decoder is chosen
	// by the stored Info alone, so the read must fail.
	setPartCompressInfo(t, env.ctx, env.db, part.ID, `{"algorithm":"lzw"}`)

	corrupted := reloadMessage(t, uc, stored.ID)
	body, err := tryWritePartBody(uc, corrupted, message.Path{2})
	require.Error(t, err, "a decompression failure must be a read error")
	require.Empty(t, body, "no bytes may be returned alongside the error")
	require.NotEqual(t, fx.Parts["2"].Body, body,
		"a failed decode must not fall back to the raw stored octets")
}

// TestDecompressionWithDisabledCodecStillWorks is what makes "switch the daemon
// off" safe for existing mail: LZW-stored parts must read through a use case
// built with compression disabled.
func TestDecompressionWithDisabledCodecStillWorks(t *testing.T) {
	fx := compressionFixtureWith(t, compressionRandomBytes(t, 64<<10))

	env := newCompressEnv(t)
	lzwUC := env.usecase(Config{Compress: compress.Config{Algorithm: compress.AlgorithmLZW}})
	acct := env.newAccount("decompress_lzw_off")

	stored := storeCompressionFixture(t, lzwUC, acct.ID, fx)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmLZW},
		thePart(t, stored, message.Path{2}).Info)

	disabledUC := env.usecase(Config{})
	disabled := reloadMessage(t, disabledUC, stored.ID)

	for _, p := range disabled.Parts {
		want, ok := fx.Parts[p.Path.String()]
		require.True(t, ok, "unexpected part path %v", p.Path)
		require.Equal(t, want.Full, fetchPartFull(t, disabledUC, disabled, p.Path),
			"part %v must decode with compression disabled", p.Path)
	}
}
