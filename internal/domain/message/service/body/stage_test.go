package body

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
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
	released         []string
	possibleOrphans  []string
	onPossibleOrphan func(ctx context.Context, id string) error
}

func (r *recordingReleaser) Release(ctx context.Context, externalID string, deduped, created bool) error {
	r.released = append(r.released, externalID)
	return nil
}

func (r *recordingReleaser) ReleasePart(ctx context.Context, part *message.NewPart) error {
	r.released = append(r.released, part.ExternalID)
	return nil
}

func (r *recordingReleaser) RegisterPossibleOrphan(ctx context.Context, id string) error {
	r.possibleOrphans = append(r.possibleOrphans, id)
	if r.onPossibleOrphan != nil {
		return r.onPossibleOrphan(ctx, id)
	}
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
	sort.Strings(names)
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
	cfg := Config{Deduplicate: dedup.DefaultConfig(true), DisableRawStore: true}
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
	sort.Strings(names)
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
// either fails loudly.
//
// A zero-length stored body is not reachable through the MIME tree storer: even
// a part with no fields stores its "\r\n" header terminator, and the root part
// of a header-only message stores its header. The tree storer accepts a
// zero-byte message outright, so production never hands storeRawPart an empty
// reader; the fallback still handles one by recovering the empty header block
// and storing its "\r\n" terminator, exactly like the tree storer. The guards
// are therefore asserted directly.
func TestStagerSkipsEmptyBody(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{Algorithm: compress.AlgorithmZstd}, nil)
	ctx := context.Background()
	acctID := uuid.NewV7()

	// Header recovery accepts an empty buffer: the fallback stores the "\r\n"
	// header terminator as the part's header block, exactly like the tree
	// storer stores a part with no fields. The terminator goes through the
	// codec like any other stored body.
	partStager := &partStager{Stager: stager}
	part, err := partStager.storeRawPart(ctx, acctID, uuid.NewV7(), memoryBuffer{})
	require.NoError(t, err)
	require.True(t, part.Content.Raw, "the fallback part is a raw blob")
	require.True(t, part.Content.RawHeader, "the empty header block was recovered")
	require.Equal(t, uint32(2), part.Content.HeaderSize, "the header block is the CRLF terminator")
	require.Zero(t, part.Content.ContentSize, "a zero-byte message has no body")
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Compression,
		"the recovered header terminator is compressed like any other part")
	require.NotEmpty(t, part.InlineBlob, "the terminator is stored as a non-empty blob")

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

	// storePartBlob's early io.EOF return, asserted directly: an empty reader
	// must yield a non-nil empty inline blob and no algorithm.
	emptyInline, err := partStager.storePartBlob(ctx, acctID, uuid.NewV7(), uuid.NewV7(),
		bytes.NewReader(nil), false, false)
	require.NoError(t, err)
	require.Equal(t, compress.Info{}, emptyInline.Info, "an empty body must record no algorithm")
	require.NotNil(t, emptyInline.Inline, "an empty body is stored as a non-nil empty slice")
	require.Empty(t, emptyInline.Inline)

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

// TestCountingWriter pins the CRLF accounting of countingWriter, including a
// pair split across two Write calls. io.Copy hands the counter whatever chunk
// the reader produced, and storePartBlob's initial InlineMaxPartSize read can
// end on the '\r' of the very CRLF that follows the part framing.
func TestCountingWriter(t *testing.T) {
	cases := []struct {
		name      string
		countLine bool
		chunks    []string
		lines     int
	}{
		{name: "single CRLF", countLine: true, chunks: []string{"\r\n"}, lines: 1},
		{name: "CRLF split across chunks", countLine: true, chunks: []string{"\r", "\n"}, lines: 1},
		{name: "split CRLF then a complete one", countLine: true, chunks: []string{"\r", "\r\n"}, lines: 1},
		{name: "two CRLF in one chunk", countLine: true, chunks: []string{"\r\n\r\n"}, lines: 2},
		{name: "two CRLF across chunks", countLine: true, chunks: []string{"\r\n", "\r\n"}, lines: 2},
		{name: "lone CR counts nothing", countLine: true, chunks: []string{"\r"}, lines: 0},
		{name: "lone LF counts nothing", countLine: true, chunks: []string{"\n"}, lines: 0},
		{name: "CR followed by CR LF counts one", countLine: true, chunks: []string{"\r\r", "\n"}, lines: 1},
		{name: "lines not requested", countLine: false, chunks: []string{"\r\n", "\r\n"}, lines: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &countingWriter{countLines: tc.countLine}

			size := 0
			for _, chunk := range tc.chunks {
				n, err := c.Write([]byte(chunk))
				require.NoError(t, err)
				require.Equal(t, len(chunk), n)
				size += len(chunk)
			}

			require.Equal(t, tc.lines, c.Lines)
			require.Equal(t, size, c.Size, "size counts every octet regardless of line counting")
		})
	}
}

// TestStagerCountsLineSplitAcrossInlineLimit pins that a CRLF falling across the
// InlineMaxPartSize boundary between storePartBlob's initial read and the
// remaining stream is counted once. The blob is the serialized root header
// followed by the body, and the initial read takes exactly InlineMaxPartSize
// bytes, so this body puts the '\r' of its first CRLF in the last byte of that
// read.
func TestStagerCountsLineSplitAcrossInlineLimit(t *testing.T) {
	const rootHeader = "Content-Type: text/plain\r\n\r\n"

	body := strings.Repeat("x", defaultInlineMaxPartSize-len(rootHeader)-1) +
		"\r\n" + "y\r\n" + "z"
	require.Equal(t, 2, strings.Count(body, "\r\n"),
		"the body must carry the split CRLF and one more, or the fallback masks the undercount")

	raw := rootHeader + body

	for _, tc := range []struct {
		name  string
		codec compress.Config
	}{
		{name: "uncompressed"},
		{name: "zstd", codec: compress.Config{Algorithm: compress.AlgorithmZstd}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stager, _, _ := newTestStager(t, Config{}, tc.codec, nil)

			prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
				time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
			require.NoError(t, err)
			t.Cleanup(func() { _ = prepared.Close() })

			root := partAtPath(t, prepared.Message, message.EmptyPath())
			require.Equal(t, uint32(len(rootHeader)), root.Content.HeaderSize,
				"precondition: the serialized root header is the fixture's header")
			require.NotEmpty(t, root.ExternalID, "the blob must outgrow the inline limit")
			require.Equal(t, uint32(len(body)), root.Content.ContentSize)
			require.Equal(t, int64(strings.Count(body, "\r\n")), root.Content.ContentLines,
				"the CRLF split across the initial read must still count one line")
			require.Equal(t, int64(strings.Count(raw, "\r\n")), root.Content.TotalLines())
		})
	}
}

// TestStagerMultipartPrologueAcrossInlineLimit pins the boundary where the
// prologue alone fills the inline read buffer, so the blob goes external and the
// delimiter that follows must stay out of it. The prologue must reach the blob
// in full and no delimiter or child byte may be copied into it.
func TestStagerMultipartPrologueAcrossInlineLimit(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)
	ctx := context.Background()

	header := "Content-Type: multipart/mixed; boundary=b\r\n\r\n"
	// The prologue alone pushes the blob one byte past the inline limit, so the
	// external path handles the delimiter boundary under test.
	prologueLen := defaultInlineMaxPartSize + 1 - len(header)
	require.Equal(t, defaultInlineMaxPartSize+1, len(header)+prologueLen,
		"the fixture must end the prologue just past the inline buffer")

	raw := header + strings.Repeat("p", prologueLen) +
		"\r\n--b\r\nContent-Type: text/plain\r\n\r\nHELLO\r\n--b--\r\n"

	prepared, err := stager.PrepareMessageBuffered(ctx, uuid.NewV7(), time.Time{}, nil,
		memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	child := partAtPath(t, prepared.Message, message.Path{1})

	require.Equal(t, uint32(len(header)), root.Content.HeaderSize)
	require.NotEmpty(t, root.ExternalID, "the blob outgrows the inline limit")

	blob := readStoreBlob(t, blobs, root.ExternalID)
	require.Equal(t, header+strings.Repeat("p", prologueLen), blob,
		"the blob is header || prologue, with no delimiter framing folded in")
	require.Len(t, blob, len(header)+prologueLen)

	// MultipartSize is the prologue (blob less header) plus both delimiters in
	// full: the first ("\r\n--b\r\n", 7) and the close ("\r\n--b--\r\n", 9).
	require.Equal(t, uint32(prologueLen+len("\r\n--b\r\n")+len("\r\n--b--\r\n")),
		root.Content.MultipartSize,
		"prologue and both delimiters, no synthesized framing")
	require.Equal(t, int64(4), root.Content.MultipartLines,
		"the prologue's own line break plus three delimiter line breaks")

	require.Equal(t, uint32(len("Content-Type: text/plain\r\n\r\n")), child.Content.HeaderSize,
		"the child header must not be truncated by a prologue spill")
	require.Equal(t, uint32(len("HELLO")), child.Content.ContentSize)
	require.Equal(t, int64(0), child.Content.ContentLines)
	require.Equal(t, "\r\n--b\r\n", string(child.Content.OpenDelimiter),
		"the child carries the delimiter that introduced it")

	var totalSize uint32
	for i := range prepared.Message.Parts {
		totalSize += prepared.Message.Parts[i].Content.TotalSize()
	}
	require.Equal(t, uint32(len(raw)), totalSize, "the parts must partition the input")

	stored, err := message.New(prepared.Message, nil)
	require.NoError(t, err)
	renderer := NewRenderer(blobs, stager.codec)

	var out bytes.Buffer
	require.NoError(t, renderer.WritePart(ctx, stored, message.EmptyPath(), &out,
		WriteOptions{Specifier: PartHeader | PartBody}))
	require.Equal(t, raw, out.String(), "the render must be lossless")
	require.Equal(t, len(raw), out.Len())
}

// TestStagerRejectsUnparseableNestedMultipart pins that a message/rfc822 whose
// inner Content-Type claims multipart but whose parameters do not parse is
// rejected as a format error instead of panicking. The raw fallback still stores
// the message losslessly when it is enabled.
func TestStagerRejectsUnparseableNestedMultipart(t *testing.T) {
	cases := []struct {
		name string
		ct   string
	}{
		{name: "bare parameter", ct: "multipart/alternative; boundary"},
		{name: "empty boundary", ct: "multipart/alternative; boundary="},
		{name: "unterminated quote", ct: `multipart/alternative; boundary="x`},
		{name: "missing subtype", ct: "multipart/;"},
		{name: "triple equals", ct: "multipart/mixed; boundary==="},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
				"--o\r\n" +
				"Content-Type: message/rfc822\r\n\r\n" +
				"From: a@b\r\n" +
				"Content-Type: " + tc.ct + "\r\n\r\n" +
				"--in\r\nContent-Type: text/plain\r\n\r\ndeep\r\n--in--\r\n" +
				"--o--\r\n"

			t.Run("raw fallback disabled reports a format error", func(t *testing.T) {
				stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)

				var err error
				require.NotPanics(t, func() {
					_, err = stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
						time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
				}, "an unparseable nested multipart must not panic")
				require.Error(t, err)

				var formatErr MessageFormatError
				require.ErrorAs(t, err, &formatErr,
					"a missing boundary is a message format error, as in storeMultipart")
				require.Contains(t, formatErr.Error(), fmt.Sprintf("%q", tc.ct),
					"the error must name the raw Content-Type that failed to parse")
			})

			t.Run("raw fallback keeps the message", func(t *testing.T) {
				stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)

				prepared := prepareMalformed(t, stager, uuid.NewV7(), time.Time{}, nil, raw)
				require.Len(t, prepared.Message.Parts, 1, "the raw fallback stores one opaque part")
				part := partAtPath(t, prepared.Message, message.EmptyPath())
				require.True(t, part.Content.RawHeader,
					"the intact root header was recovered for metadata")
				require.Equal(t, raw, string(part.InlineBlob))
			})
		})
	}
}

// prepareMalformed stages raw through PrepareMessageBuffered, which must fail
// to walk it as a MIME tree and take the raw fallback.
func prepareMalformed(
	t *testing.T, stager *Stager, acctID uuid.UUID,
	date time.Time, flags []string, raw string,
) *PreparedMessage {
	t.Helper()

	prepared, err := stager.PrepareMessageBuffered(context.Background(), acctID, date, flags,
		memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
	require.NoError(t, err, "a malformed message must still be storable")
	t.Cleanup(func() { _ = prepared.Close() })
	return prepared
}

// TestStagerRawFallbackStoresWholeMessage pins the fallback contract: a message
// that cannot be walked as a MIME tree is stored as exactly one opaque part
// carrying the whole input, and nothing is published. A header block that still
// parses is recovered for metadata; garbage headers are stored as-is.
func TestStagerRawFallbackStoresWholeMessage(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		// headerSize is the size of the header block recovered for metadata,
		// zero when no header could be recovered.
		headerSize uint32
	}{
		{
			name: "header line without colon",
			raw:  "garbage without headers\r\n\r\nbody",
		},
		{
			name: "binary garbage",
			raw:  "\x00\x01\x02 binary garbage",
		},
		{
			name:       "multipart without boundary parameter",
			raw:        "From: a@example.com\r\nContent-Type: multipart/mixed\r\n\r\nbody",
			headerSize: uint32(len("From: a@example.com\r\nContent-Type: multipart/mixed\r\n\r\n")),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stager, blobs, temp := newTestStager(t, Config{}, compress.Config{}, nil)
			prepared := prepareMalformed(t, stager, uuid.NewV7(), time.Time{}, nil, tc.raw)

			require.Len(t, prepared.Message.Parts, 1, "the fallback stores one opaque part")
			part := prepared.Message.Parts[0]
			require.Equal(t, message.EmptyPath(), part.Path)
			require.Equal(t, prepared.Message.ID, part.ID,
				"the sole part is identified by the message ID")
			require.Zero(t, part.Order)
			require.False(t, part.Content.IsMIMEPart,
				"the fallback part is a root part, not a MIME child")
			require.True(t, part.Content.Raw, "the fallback part is a raw blob")
			require.Equal(t, tc.headerSize > 0, part.Content.RawHeader,
				"a parseable header block is recovered for metadata")
			require.Equal(t, []byte(tc.raw), part.InlineBlob,
				"the stored octets must be byte-identical to the input")
			require.Equal(t, tc.headerSize, part.Content.HeaderSize)
			require.Equal(t, uint32(len(tc.raw))-tc.headerSize, part.Content.ContentSize,
				"everything but the recovered header block counts as content")
			require.Empty(t, part.ExternalID, "a body below the inline limit stays inline")
			require.Equal(t, compress.Info{}, part.Compression)
			require.False(t, part.Deduped)
			require.False(t, part.Created, "an inline part publishes no blob")

			require.Empty(t, storeNames(blobs), "the fallback must not touch the blob store")
			require.Empty(t, storeNames(temp))

			// The result must be committable: the same validation a successful
			// staging result goes through.
			msg, err := message.New(prepared.Message, nil)
			require.NoError(t, err)
			require.Equal(t, uint32(len(tc.raw)), msg.TotalSize)
		})
	}
}

func TestStagerRawFallbackWithHeaderStoresWholeMessage(t *testing.T) {
	cases := []struct {
		name string
		hdr  textproto.Header
		raw  string
	}{
		{
			name: "multipart without boundaries",
			hdr: textproto.HeaderFromMap(map[string][]string{
				"Content-Type": {"multipart/mixed"},
			}),
			raw: "garbage without boundaries\r\n\r\nbody",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stager, blobs, temp := newTestStager(t, Config{}, compress.Config{}, nil)

			prepared, err := stager.PrepareMessageBodyBuffered(context.Background(), uuid.NewV7(), time.Time{}, nil,
				tc.hdr, memoryBuffer{buf: *bytes.NewBufferString(tc.raw), len: len(tc.raw)})
			require.NoError(t, err, "a malformed message must still be storable")
			t.Cleanup(func() { _ = prepared.Close() })

			require.Len(t, prepared.Message.Parts, 1, "the fallback stores one opaque part")
			part := prepared.Message.Parts[0]
			require.Equal(t, message.EmptyPath(), part.Path)
			require.Equal(t, prepared.Message.ID, part.ID,
				"the sole part is identified by the message ID")
			require.Zero(t, part.Order)
			require.False(t, part.Content.IsMIMEPart,
				"the fallback part is a root part, not a MIME child")
			require.True(t, part.Content.Raw, "the fallback part is a raw blob")
			require.True(t, part.Content.RawHeader,
				"the caller-parsed header is recovered for metadata")
			// The fallback writes the caller's header block in front of the
			// buffered body, so the blob holds the synthesized header plus raw.
			const headerBlock = "Content-Type: multipart/mixed\r\n\r\n"
			require.Equal(t, []byte(headerBlock+tc.raw), part.InlineBlob,
				"the stored octets are the caller header followed by the input")
			require.Equal(t, uint32(len(headerBlock)), part.Content.HeaderSize)
			require.Equal(t, uint32(len(tc.raw)), part.Content.ContentSize,
				"the buffered body counts as content")
			require.Empty(t, part.ExternalID, "a body below the inline limit stays inline")
			require.Equal(t, compress.Info{}, part.Compression)
			require.False(t, part.Deduped)
			require.False(t, part.Created, "an inline part publishes no blob")

			require.Empty(t, storeNames(blobs), "the fallback must not touch the blob store")
			require.Empty(t, storeNames(temp))

			// The result must be committable: the same validation a successful
			// staging result goes through.
			msg, err := message.New(prepared.Message, nil)
			require.NoError(t, err)
			require.Equal(t, uint32(len(headerBlock))+uint32(len(tc.raw)), msg.TotalSize,
				"the header block and the body partition the stored message")
		})
	}
}

// TestStagerRawFallbackPreservesMetadata pins that the fallback does not lose
// the caller-supplied internal date and flags, which the parsed path records.
func TestStagerRawFallbackPreservesMetadata(t *testing.T) {
	stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)
	acctID := uuid.NewV7()
	date := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	flags := []string{"\\Seen", "\\Flagged"}

	prepared := prepareMalformed(t, stager, acctID, date, flags, "garbage without headers\r\n\r\nbody")
	require.True(t, date.Equal(prepared.Message.Date), "internal date must survive the fallback")
	require.Equal(t, flags, prepared.Message.Flags, "flags must survive the fallback")

	msg, err := message.New(prepared.Message, nil)
	require.NoError(t, err)
	require.True(t, date.Equal(msg.ReceivedAt),
		"the internal date becomes the received date of the stored message")
	require.Equal(t, flags, msg.Flags)
}

// TestStagerRawFallbackCompressed pins that the fallback goes through the same
// codec as a parsed part: the stored octets are compressed, the part names the
// algorithm, and the message renders back to the exact input.
func TestStagerRawFallbackCompressed(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{Algorithm: compress.AlgorithmZstd}, nil)
	raw := "garbage without headers\r\n\r\n" + strings.Repeat("compress me ", 100)

	prepared := prepareMalformed(t, stager, uuid.NewV7(), time.Time{}, nil, raw)
	part := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Compression)
	require.NotEmpty(t, part.InlineBlob)
	require.NotEqual(t, raw, string(part.InlineBlob), "the stored octets must be compressed")
	require.Equal(t, uint32(len(raw)), part.Content.ContentSize,
		"the size describes the plaintext, not the compressed frame")

	decoded, err := stager.codec.ReadBytes(part.Compression, part.InlineBlob)
	require.NoError(t, err)
	require.Equal(t, raw, string(decoded), "the stored bytes must decode to the exact input")

	// The reader side must see the stored message exactly as it was written:
	// a client that APPENDs a malformed message and FETCHes it back gets the
	// same bytes.
	stored, err := message.New(prepared.Message, nil)
	require.NoError(t, err)

	var out strings.Builder
	renderer := NewRenderer(blobs, stager.codec)
	require.NoError(t, renderer.WritePart(context.Background(), stored, message.EmptyPath(),
		&out, WriteOptions{Specifier: PartDefault}))
	require.Equal(t, raw, out.String())
}

// TestStagerRawFallbackDiscardsPartialStaging pins that a parse failure after
// some parts were already staged leaves no trace of them: the result carries
// only the raw part, and the stores hold only its blob.
func TestStagerRawFallbackDiscardsPartialStaging(t *testing.T) {
	releaser := &recordingReleaser{}
	cfg := Config{Deduplicate: dedup.DefaultConfig(true)}
	stager, blobs, temp := newTestStager(t, cfg, compress.Config{}, releaser)
	acctID := uuid.NewV7()

	// The attachment is staged before the deeply nested sibling fails the walk.
	raw := attachmentWithDeepSiblingRaw(strings.Repeat("a", 20000))
	prepared := prepareMalformed(t, stager, acctID, time.Time{}, nil, raw)

	require.Len(t, prepared.Message.Parts, 1, "the partially staged tree must not leak into the result")
	part := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Equal(t, message.EmptyPath(), part.Path)
	// The intact root header is recovered for metadata; the blob still holds
	// the whole input.
	headerSize := uint32(strings.Index(raw, "\r\n\r\n") + 4)
	require.True(t, part.Content.RawHeader, "the intact root header was recovered")
	require.Equal(t, headerSize, part.Content.HeaderSize)
	require.Equal(t, uint32(len(raw))-headerSize, part.Content.ContentSize)

	// The only object is the raw part's own blob: the attachment staged before
	// the deep sibling failed must not be published.
	require.Equal(t, []string{part.ExternalID}, storeNames(blobs),
		"the discarded attachment stage must not be published")
	require.True(t, part.Created, "this write published the blob")

	require.Empty(t, storeNames(temp), "the discarded staging temp objects must be cleaned up")
	require.Empty(t, releaser.released, "nothing was committed, so no tombstone may be registered")
	require.Equal(t, raw, readStoreBlob(t, blobs, part.ExternalID),
		"the stored blob must be the whole input")
}

// TestStagerRawFallbackViaTempBuffer exercises the fallback over a buffer that
// lives in the temp store, which forces the reopen after the failed parse.
func TestStagerRawFallbackViaTempBuffer(t *testing.T) {
	// Small enough that the message is buffered in the temp store, large enough
	// that the raw part is stored externally.
	cfg := Config{MemoryBufferMaxSize: 16}
	stager, blobs, temp := newTestStager(t, cfg, compress.Config{}, nil)
	acctID := uuid.NewV7()

	raw := "header line without colon\r\n" + strings.Repeat("x", 20000)
	date := time.Date(2021, 6, 7, 8, 9, 10, 0, time.UTC)
	flags := []string{"\\Seen"}
	prepared, err := stager.PrepareMessage(context.Background(), acctID, date, flags,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err, "a malformed buffered message must still be storable")
	t.Cleanup(func() { _ = prepared.Close() })

	require.Len(t, prepared.Message.Parts, 1)
	require.True(t, date.Equal(prepared.Message.Date),
		"PrepareMessage must forward the internal date through the fallback")
	require.Equal(t, flags, prepared.Message.Flags)
	part := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Equal(t, uint32(len(raw)), part.Content.ContentSize)
	require.Empty(t, part.InlineBlob, "a body above the inline limit is external")
	require.NotEmpty(t, part.ExternalID)

	wantName := acctID.String() + "_" + prepared.Message.ID.String() + "_" + prepared.Message.ID.String()
	require.Equal(t, []string{wantName}, storeNames(blobs),
		"both the staging buffer and the fallback buffer must leave no object behind")
	require.Empty(t, storeNames(temp), "the temporary buffers must be deleted")
	require.Equal(t, raw, readStoreBlob(t, blobs, part.ExternalID))
}

// failingCreateStore fails every Create, so the fallback's blob write fails.
type failingCreateStore struct {
	*storememory.Store
	err error
}

func (s *failingCreateStore) Create(ctx context.Context, path string) (blob.Writer, error) {
	return nil, s.err
}

// failingSecondOpenBuffer fails the second Open, as a temp store that loses the
// buffered object between the parse attempt and the fallback would.
type failingSecondOpenBuffer struct {
	raw   string
	opens int
}

func (b *failingSecondOpenBuffer) Open(ctx context.Context) (io.ReadCloser, error) {
	b.opens++
	if b.opens == 2 {
		return nil, errors.New("reopen failed")
	}
	return memReader{Reader: bytes.NewReader([]byte(b.raw))}, nil
}

func (b *failingSecondOpenBuffer) ReadBytes(ctx context.Context) ([]byte, error) {
	return []byte(b.raw), nil
}

func (b *failingSecondOpenBuffer) Len() int { return len(b.raw) }

func (b *failingSecondOpenBuffer) Close() error { return nil }

func TestStagerRawFallbackErrorPaths(t *testing.T) {
	const malformed = "garbage without headers\r\n\r\nbody"

	t.Run("raw store disabled reports the parse error", func(t *testing.T) {
		stager, blobs, temp := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)

		prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(), time.Time{}, nil,
			memoryBuffer{buf: *bytes.NewBufferString(malformed), len: len(malformed)})
		require.Error(t, err, "a malformed message must be rejected when the fallback is off")
		require.Nil(t, prepared)
		require.Contains(t, err.Error(), "read header", "the parse error must not be disguised")
		require.Empty(t, storeNames(blobs))
		require.Empty(t, storeNames(temp))
	})

	t.Run("raw store disabled reports the parse error (body only buffer)", func(t *testing.T) {
		stager, blobs, temp := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)

		hdr := textproto.Header{}
		hdr.Add("Content-Type", "multipart/mixed")

		prepared, err := stager.PrepareMessageBodyBuffered(context.Background(), uuid.NewV7(), time.Time{}, nil,
			hdr, memoryBuffer{buf: *bytes.NewBufferString(malformed), len: len(malformed)})
		require.Error(t, err, "a malformed message must be rejected when the fallback is off")
		require.Nil(t, prepared)
		require.Contains(t, err.Error(), "missing boundary param", "the parse error must not be disguised")
		require.Empty(t, storeNames(blobs))
		require.Empty(t, storeNames(temp))
	})

	t.Run("blob create failure propagates", func(t *testing.T) {
		blobs := storememory.New()
		temp := storememory.New()
		failing := &failingCreateStore{Store: blobs, err: errors.New("create failed")}
		releaser := &recordingReleaser{}
		svc, err := dedup.New(dedup.Config{}, failing, temp)
		require.NoError(t, err)
		stager := NewStager(Config{}, failing, temp, lockmemory.New(), mustCodec(t), svc, releaser)

		// Above the inline limit, so the fallback has to create a blob.
		raw := "garbage without headers\r\n\r\n" + strings.Repeat("x", 20000)
		prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(), time.Time{}, nil,
			memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
		require.Error(t, err, "a failed blob write must fail the staging")
		require.Nil(t, prepared)
		require.Contains(t, err.Error(), "create failed")
		require.Empty(t, storeNames(blobs))
		require.Empty(t, storeNames(temp))
		require.Empty(t, releaser.released)
	})
}

// unknownOutcomeStore delegates to an inner store but reports an unconfirmed
// publication after committing the failAt-th successful Close.
type unknownOutcomeStore struct {
	*storememory.Store

	failAt     int32
	closeCount atomic.Int32
	onUnknown  func()

	mu      sync.Mutex
	deleted []string
}

func (s *unknownOutcomeStore) Create(ctx context.Context, path string) (blob.Writer, error) {
	w, err := s.Store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	return &unknownOutcomeWriter{Writer: w, store: s}, nil
}

func (s *unknownOutcomeStore) Delete(ctx context.Context, path string) error {
	s.mu.Lock()
	s.deleted = append(s.deleted, path)
	s.mu.Unlock()
	return s.Store.Delete(ctx, path)
}

func (s *unknownOutcomeStore) deletedNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deleted...)
}

type unknownOutcomeWriter struct {
	blob.Writer
	store *unknownOutcomeStore
}

func (w *unknownOutcomeWriter) Close() error {
	if err := w.Writer.Close(); err != nil {
		return err
	}
	if w.store.failAt != 0 && w.store.closeCount.Add(1) == w.store.failAt {
		if w.store.onUnknown != nil {
			w.store.onUnknown()
		}
		return fmt.Errorf("simulated unconfirmed publication: %w", blob.ErrPublicationUnknown)
	}
	return nil
}

// lockStateLocker tracks which names are currently locked.
type lockStateLocker struct {
	inner *lockmemory.Locker
	mu    sync.Mutex
	held  map[string]bool
}

func newLockStateLocker() *lockStateLocker {
	return &lockStateLocker{inner: lockmemory.New(), held: make(map[string]bool)}
}

func (l *lockStateLocker) Lock(ctx context.Context, name string) (func() error, error) {
	release, err := l.inner.Lock(ctx, name)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.held[name] = true
	l.mu.Unlock()
	return func() error {
		l.mu.Lock()
		l.held[name] = false
		l.mu.Unlock()
		return release()
	}, nil
}

func (l *lockStateLocker) isHeld(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[name]
}

// TestPrepareMessageUnknownPublication covers registration and cleanup when a
// hash-key publication commits but its outcome is unconfirmed.
func TestPrepareMessageUnknownPublication(t *testing.T) {
	t.Run("hash key registration and adoption", func(t *testing.T) {
		blobs := &unknownOutcomeStore{Store: storememory.New(), failAt: 1}
		temp := storememory.New()
		cfg := dedup.DefaultConfig(true)
		svc, err := dedup.New(cfg, blobs, temp)
		require.NoError(t, err)
		locks := newLockStateLocker()
		releaser := &recordingReleaser{}
		releaser.onPossibleOrphan = func(ctx context.Context, id string) error {
			require.NoError(t, ctx.Err(), "registration must not inherit request cancellation")
			_, bounded := ctx.Deadline()
			require.True(t, bounded, "registration must use a bounded cleanup context")
			require.True(t, locks.isHeld(id), "registration must happen while the lock is held")
			return nil
		}
		stager := NewStager(Config{Deduplicate: cfg}, blobs, temp, locks, mustCodec(t), svc, releaser)
		ctx := context.Background()
		raw := multipartRawWithAttachment(strings.Repeat("u", 20000))

		prepared, err := stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
		require.Nil(t, prepared, "failed preparation must yield no message with durable part references")
		require.ErrorIs(t, err, blob.ErrPublicationUnknown)

		ids := dedupNames(blobs.Store)
		require.Len(t, ids, 1)
		require.Equal(t, []string{ids[0]}, releaser.possibleOrphans)
		require.Empty(t, releaser.released, "an ambiguous publication must not be released as created")
		require.False(t, locks.isHeld(ids[0]), "failed finalization must release the blob lock")
		require.Empty(t, blobs.deletedNames(), "the ambiguous destination must not be deleted")
		require.Zero(t, temp.Len(), "the staging source must be discarded")

		committed := readStoreBlob(t, blobs.Store, ids[0])

		prepared, err = stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
		require.NoError(t, err, "retrying the same content must adopt the committed object")
		t.Cleanup(func() { _ = prepared.Close() })
		part := partAtPath(t, prepared.Message, message.Path{2})
		require.Equal(t, ids[0], part.ExternalID)
		require.True(t, part.Deduped)
		require.False(t, part.Created, "the retry must adopt rather than overwrite")
		require.Equal(t, int32(1), blobs.closeCount.Load(), "adoption must not publish another object")
		require.Equal(t, committed, readStoreBlob(t, blobs.Store, ids[0]))
	})

	t.Run("non-deduplicated unknown write stays a failure", func(t *testing.T) {
		blobs := &unknownOutcomeStore{Store: storememory.New(), failAt: 1}
		temp := storememory.New()
		svc, err := dedup.New(dedup.Config{}, blobs, temp)
		require.NoError(t, err)
		releaser := &recordingReleaser{}
		stager := NewStager(Config{}, blobs, temp, newLockStateLocker(), mustCodec(t), svc, releaser)
		raw := multipartRawWithAttachment(strings.Repeat("n", 20000))

		prepared, err := stager.PrepareMessage(context.Background(), uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
		require.Nil(t, prepared)
		require.ErrorIs(t, err, blob.ErrPublicationUnknown)
		require.Empty(t, releaser.possibleOrphans, "a generated name is not a hash-key orphan")
		require.Empty(t, releaser.released)
		require.Empty(t, blobs.deletedNames(), "the ambiguous destination must not be deleted")
		require.Empty(t, dedupNames(blobs.Store))
		require.Len(t, storeNames(blobs.Store), 1, "the committed generated-name object remains on the store")
	})

	t.Run("eligible below min size keeps generated name and registers no orphan", func(t *testing.T) {
		blobs := &unknownOutcomeStore{Store: storememory.New(), failAt: 1}
		temp := storememory.New()
		cfg := dedup.DefaultConfig(true)
		svc, err := dedup.New(cfg, blobs, temp)
		require.NoError(t, err)
		releaser := &recordingReleaser{}
		stager := NewStager(Config{Deduplicate: cfg}, blobs, temp, newLockStateLocker(), mustCodec(t), svc, releaser)
		// Above the 8 KiB inline limit, below dedup.DefaultMinSize (16 KiB):
		// the part is eligible for dedup but published under a generated name.
		raw := multipartRawWithAttachment(strings.Repeat("m", 9000))

		prepared, err := stager.PrepareMessage(context.Background(), uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
		require.Nil(t, prepared)
		require.ErrorIs(t, err, blob.ErrPublicationUnknown)
		require.Empty(t, dedupNames(blobs.Store), "a below-MinSize part must not use the dedup prefix")
		require.Empty(t, releaser.possibleOrphans, "a generated name is not a hash-key orphan")
		require.Empty(t, releaser.released)
		require.Empty(t, blobs.deletedNames(), "the ambiguous destination must not be deleted")
		require.Len(t, storeNames(blobs.Store), 1, "the committed generated-name object remains on the store")
		require.Empty(t, storeNames(temp), "the staging source must be discarded")
	})

	t.Run("registration failure joins errors and keeps prior cleanup", func(t *testing.T) {
		blobs := &unknownOutcomeStore{Store: storememory.New(), failAt: 2}
		temp := storememory.New()
		cfg := dedup.DefaultConfig(true)
		svc, err := dedup.New(cfg, blobs, temp)
		require.NoError(t, err)
		locks := newLockStateLocker()
		releaser := &recordingReleaser{}
		regErr := errors.New("orphan registration failed")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		blobs.onUnknown = cancel
		releaser.onPossibleOrphan = func(regCtx context.Context, id string) error {
			require.NoError(t, regCtx.Err(), "registration must survive request cancellation")
			_, bounded := regCtx.Deadline()
			require.True(t, bounded, "registration must use a bounded cleanup context")
			require.True(t, locks.isHeld(id), "registration must happen before unlock")
			return regErr
		}
		stager := NewStager(Config{Deduplicate: cfg}, blobs, temp, locks, mustCodec(t), svc, releaser)
		bodyA := strings.Repeat("p", 20000)
		bodyB := strings.Repeat("q", 20000)
		raw := multipartAttachments(bodyA, bodyB)

		prepared, err := stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
		require.Nil(t, prepared)
		require.ErrorIs(t, err, blob.ErrPublicationUnknown, "the publication error must remain identifiable")
		require.ErrorIs(t, err, regErr, "a registration failure must be joined with the publication error")
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Len(t, releaser.possibleOrphans, 1)
		require.Len(t, releaser.released, 1, "the prior successful publication must still be released")
		require.Contains(t, releaser.possibleOrphans[0], dedup.NamePrefix)
		require.Contains(t, releaser.released[0], dedup.NamePrefix)
		require.NotEqual(t, releaser.possibleOrphans[0], releaser.released[0])
		require.Empty(t, blobs.deletedNames(), "neither published key may be deleted")
		require.Len(t, storeNames(blobs.Store), 2, "both published objects remain intact")
		require.False(t, locks.isHeld(releaser.possibleOrphans[0]),
			"failed finalization must release the lock of the failed publication")
		require.False(t, locks.isHeld(releaser.released[0]),
			"failed finalization must release the lock of the prior publication")
		require.Empty(t, storeNames(temp), "staging sources must be discarded")

		published := dedupNames(blobs.Store)
		for _, body := range []string{bodyA, bodyB} {
			found := false
			for _, name := range published {
				if strings.Contains(readStoreBlob(t, blobs.Store, name), body) {
					found = true
				}
			}
			require.True(t, found, "published key content must remain intact")
		}
	})
}

// TestMessage_ExternalPartAccountingCountLinesFalse pins what the counter reports
// when the caller does not ask for lines. storeRFC822 is the one countLines=false
// call site, and its blob is always a header ending in LF, so no message-level
// assertion can distinguish correct accounting from a counter that counts lines
// anyway. Assert the contract directly instead.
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
	// Lines are not requested, so they are not reported. The produced blob still
	// ends in LF; an implementation that counts lines anyway contradicts
	// storedBlob's documented invariant.
	require.Zero(t, blob.Lines)
	require.NoError(t, partStager.discard())
}
