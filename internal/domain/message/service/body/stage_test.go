package body

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/stretchr/testify/require"
)

// newTestStager builds a stager over two fresh memory stores and a codec with
// the given configuration. releaser may be nil for tests that never fail.
func newTestStager(t *testing.T, cfg Config, codecCfg compress.Config, releaser Releaser) (*Stager, *storememory.Store, *storememory.Store) {
	t.Helper()

	blobs := storememory.New()
	temp := storememory.New()
	codec, err := compress.New(codecCfg)
	require.NoError(t, err)
	svc, err := dedup.New(cfg.Deduplicate, blobs, temp)
	require.NoError(t, err)

	return NewStager(cfg, blobs, temp, lockmemory.New(), codec, svc, releaser), blobs, temp
}

// recordingReleaser records every release it is asked to perform, so a test can
// assert that no tombstone was registered without a database.
type recordingReleaser struct {
	released []string
}

func (r *recordingReleaser) Release(ctx context.Context, externalID string, deduped, created bool) error {
	r.released = append(r.released, externalID)
	return nil
}

func (r *recordingReleaser) ReleasePart(ctx context.Context, part *message.NewPart) error {
	r.released = append(r.released, part.ExternalID)
	return nil
}

// dedupNames returns the sorted names of the objects under the dedup prefix.
func dedupNames(store *storememory.Store) []string {
	names := make([]string, 0, len(store.Blobs))
	for name := range store.Blobs {
		if strings.HasPrefix(name, dedup.NamePrefix) {
			names = append(names, name)
		}
	}
	return names
}

// attachmentWithDeepSiblingRaw builds a message whose first sibling is a large
// attachment and whose second sibling nests past MaxPartNesting, so staging
// fails after the attachment was already staged.
func attachmentWithDeepSiblingRaw(body string) string {
	var deep strings.Builder
	for i := 1; i < 11; i++ {
		deep.WriteString("--lvl" + string(rune('0'+i-1)) + "\r\nContent-Type: multipart/mixed; boundary=lvl" + string(rune('0'+i)) + "\r\n\r\n")
	}
	deep.WriteString("--lvl10\r\nContent-Type: text/plain\r\n\r\ndeep\r\n")
	for i := 10; i >= 0; i-- {
		deep.WriteString("--lvl" + string(rune('0'+i)) + "--\r\n")
	}

	return "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"a.txt\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz\r\n" +
		"Content-Type: multipart/mixed; boundary=lvl0\r\n\r\n" +
		deep.String() +
		"--xyz--\r\n"
}

// TestStagerDiscardReleasesWithoutPublishing covers the discard path: staging
// that fails part-way must leave no object behind and must not register a
// publish-time tombstone.
func TestStagerDiscardReleasesWithoutPublishing(t *testing.T) {
	releaser := &recordingReleaser{}
	cfg := Config{Deduplicate: dedup.DefaultConfig(true)}
	stager, blobs, temp := newTestStager(t, cfg, compress.Config{}, releaser)
	ctx := context.Background()
	acctID := uuid.NewV7()

	raw := attachmentWithDeepSiblingRaw(strings.Repeat("a", 20000))
	buff := memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)}

	_, err := stager.PrepareMessageBuffered(ctx, acctID, time.Now(), nil, buff)
	require.Error(t, err, "the deep nested part must fail the staging")
	require.Empty(t, dedupNames(blobs), "a discarded stage must not publish a deduplicated blob")
	require.Empty(t, storeNames(blobs), "a discarded write must leave no object behind")
	require.Empty(t, storeNames(temp), "the staging temp store must be cleaned up")
	require.Empty(t, releaser.released, "nothing was committed, so no tombstone may be registered")
}

// storeNames returns the sorted names of every object in the store.
func storeNames(store *storememory.Store) []string {
	names := make([]string, 0, len(store.Blobs))
	for name := range store.Blobs {
		names = append(names, name)
	}
	return names
}

// TestStagerDeduplicatesAttachmentsOnly backs the eligibility split end to end:
// with AttachmentsOnly set, a large attachment is published under the dedup
// prefix while an equally large inline body keeps a generated name.
func TestStagerDeduplicatesAttachmentsOnly(t *testing.T) {
	cfg := Config{Deduplicate: dedup.DefaultConfig(true)}
	stager, blobs, _ := newTestStager(t, cfg, compress.Config{}, nil)
	ctx := context.Background()

	body := strings.Repeat("x", 32<<10)
	raw := "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"a.bin\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz--\r\n"

	prepared, err := stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })

	inline := partAtPath(t, prepared.Message, message.Path{1})
	attachment := partAtPath(t, prepared.Message, message.Path{2})
	require.NotEmpty(t, inline.ExternalID, "the inline body is above the inline threshold")
	require.NotEmpty(t, attachment.ExternalID, "the attachment is above the inline threshold")
	require.NotContains(t, inline.ExternalID, dedup.NamePrefix,
		"an inline part keeps a generated name when only attachments count")

	published := dedupNames(blobs)
	require.Equal(t, []string{attachment.ExternalID}, published,
		"exactly the attachment must be published under the dedup prefix")
}

func partAtPath(t *testing.T, msg *message.NewMsg, path message.Path) *message.NewPart {
	t.Helper()

	for i := range msg.Parts {
		if msg.Parts[i].Path.Equals(path) {
			return &msg.Parts[i]
		}
	}
	require.FailNow(t, "message has no part at the given path")
	return nil
}

// TestStagerSkipsEmptyBody pins both emptiness guards: the early io.EOF return in
// storePartBlob and encodeInline's own guard, so a future refactor that drops
// either fails loudly. Moved here from usecase with the staging path.
//
// A zero-length stored body is not reachable through the MIME tree storer: even
// a part with no fields stores its "\r\n" header terminator, and the root part
// of a header-only message stores its header. The raw fallback is the only
// caller that can hand storePartBlob an empty reader (a zero-byte message whose
// header read fails), so the guard is asserted there and through encodeInline.
func TestStagerSkipsEmptyBody(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{Algorithm: compress.AlgorithmZstd}, nil)
	ctx := context.Background()
	acctID := uuid.NewV7()

	// The raw fallback with an empty body must not hand anything to the codec.
	partStager := &partStager{Stager: stager}
	part, err := partStager.storeRawPart(ctx, acctID, uuid.NewV7(), memoryBuffer{})
	require.NoError(t, err)
	require.Equal(t, compress.Info{}, part.Compression, "an empty body must record no algorithm")
	require.NotNil(t, part.InlineBlob, "an empty body is stored as a non-nil empty slice")
	require.Empty(t, part.InlineBlob)

	// encodeInline's contract directly: an empty input is never compressed, and
	// a non-empty one is, so the guard is a real branch.
	encoded, info, err := partStager.encodeInline(nil)
	require.NoError(t, err)
	require.Empty(t, encoded)
	require.Equal(t, compress.Info{}, info)

	encoded, info, err = partStager.encodeInline([]byte("hello"))
	require.NoError(t, err)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, info)
	require.NotEqual(t, []byte("hello"), encoded)

	// The store path keeps a body that is not empty compressed too: storePartBlob
	// takes the end-of-input branch and encodes it inline, so the positive control
	// above is not the only place a non-empty body reaches the codec.
	content := bytes.Repeat([]byte("hello "), 128)
	inlineBlob, err := partStager.storePartBlob(ctx, acctID, uuid.NewV7(), uuid.NewV7(),
		bytes.NewReader(content), false, false)
	require.NoError(t, err)
	require.NotEqual(t, compress.Info{}, inlineBlob.Info,
		"a stored body must record the codec that encoded it")
	require.NotEmpty(t, inlineBlob.Inline)
	require.NotEqual(t, content, inlineBlob.Inline, "the stored bytes must differ from the input")

	// storeExternalBlob is unreachable from production with an empty reader:
	// storePartBlob intercepts io.EOF and short reads and keeps those bodies
	// inline, so the external branch always sees at least InlineMaxPartSize
	// bytes. The test drives the helper directly to pin what it does anyway.
	//
	// The streaming codec still emits a frame for an empty body (13 bytes for
	// zstd), so the record must name the algorithm those bytes were written
	// with. Claiming Info{} would serve the frame itself as content.
	empty, err := partStager.storeExternalBlob(ctx, acctID, uuid.NewV7(), uuid.NewV7(),
		bytes.NewReader(nil), false, false)
	require.NoError(t, err)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, empty.Info,
		"the bytes stored for an empty body are a frame, so Info must name the codec")
	require.Zero(t, empty.Size)

	// Round-trip the stored octets: the frame must decode back to an empty body
	// through the same path a reader uses, which fails if Info does not describe
	// what was written.
	require.Len(t, partStager.pending, 1)
	_, err = partStager.pending[0].stage.Publish(ctx)
	require.NoError(t, err)
	stored := readStoreBlob(t, blobs, empty.ExternalID)
	require.NotEmpty(t, stored, "the codec writes a frame even for an empty body")
	decoded, err := stager.codec.ReadBytes(empty.Info, []byte(stored))
	require.NoError(t, err)
	require.Empty(t, decoded, "the stored frame must decode back to the empty body")
}

// readStoreBlob returns the bytes stored under id, failing the test on a read
// error.
func readStoreBlob(t *testing.T, store *storememory.Store, id string) string {
	t.Helper()

	r, err := store.Open(context.Background(), id)
	require.NoError(t, err)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return string(data)
}

// TestStagerCanDeduplicate pins all four branches of canDeduplicate directly.
// Only the "attachment, enabled, AttachmentsOnly" path is otherwise exercised
// end-to-end, so the disabled branch, the filtering-off branch and the
// case-insensitive comparison have no other coverage.
func TestStagerCanDeduplicate(t *testing.T) {
	disposition := func(v string) *message.Disposition {
		return &message.Disposition{Value: v}
	}

	cases := []struct {
		name string
		cfg  dedup.Config
		data *message.ContentPartData
		want bool
	}{
		{
			name: "disabled rejects an attachment",
			cfg:  dedup.Config{},
			data: &message.ContentPartData{Disposition: disposition("attachment")},
			want: false,
		},
		{
			name: "filtering off admits a part without disposition",
			cfg:  dedup.Config{Enabled: true},
			data: &message.ContentPartData{},
			want: true,
		},
		{
			name: "filtering off admits an inline part",
			cfg:  dedup.Config{Enabled: true},
			data: &message.ContentPartData{Disposition: disposition("inline")},
			want: true,
		},
		{
			name: "uppercase attachment matches case-insensitively",
			cfg:  dedup.Config{Enabled: true, AttachmentsOnly: true},
			data: &message.ContentPartData{Disposition: disposition("ATTACHMENT")},
			want: true,
		},
		{
			name: "inline is rejected when only attachments count",
			cfg:  dedup.Config{Enabled: true, AttachmentsOnly: true},
			data: &message.ContentPartData{Disposition: disposition("inline")},
			want: false,
		},
		{
			name: "no disposition is rejected when only attachments count",
			cfg:  dedup.Config{Enabled: true, AttachmentsOnly: true},
			data: &message.ContentPartData{},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stager := NewStager(Config{Deduplicate: tc.cfg}, storememory.New(), storememory.New(),
				lockmemory.New(), mustCodec(t), nil, nil)
			require.Equal(t, tc.want, stager.canDeduplicate(tc.data))
		})
	}
}

func mustCodec(t *testing.T) *compress.Codec {
	t.Helper()

	codec, err := compress.New(compress.Config{})
	require.NoError(t, err)
	return codec
}

// TestMessage_ExternalPartAccountingCountLinesFalse pins what the counter reports
// when the caller does not ask for lines. storeRFC822 is the one countLines=false
// call site, and its blob is always a header ending in LF, so no message-level
// assertion can distinguish correct accounting from a counter that records
// LastByte (or lines) anyway. Assert the contract directly instead.
//
// Moved here from usecase with the stager: storePartBlob is an unexported
// (*partStager) method now.
func TestMessage_ExternalPartAccountingCountLinesFalse(t *testing.T) {
	stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)
	ctx := context.Background()
	acctID := uuid.NewV7()

	const lines = 200
	body := strings.Repeat(strings.Repeat("a", 99)+"\r\n", lines)

	msgID := uuid.NewV7()
	partStager := &partStager{Stager: stager}
	blob, err := partStager.storePartBlob(ctx, acctID, msgID, uuid.NewV7(),
		strings.NewReader(body), false, false)
	require.NoError(t, err)
	require.NotEmpty(t, blob.ExternalID, "the body must be big enough to be external")

	// Size is always counted: every caller needs it.
	require.Equal(t, len(body), blob.Size)
	// Neither lines nor the last byte are requested, so neither is reported. The
	// produced blob still ends in LF; an implementation that records LastByte
	// anyway contradicts storedBlob's documented invariant.
	require.Zero(t, blob.Lines)
	require.Zero(t, blob.LastByte)
	require.NoError(t, partStager.discard())
}
