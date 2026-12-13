package body

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/testutils"
	"github.com/stretchr/testify/require"
)

// stageAndRender stages raw as a message tree, renders its root back and reports
// the size PartSize claims for the same options, failing the test on any error.
func stageAndRender(t *testing.T, stager *Stager, blobs *storememory.Store, raw string) (*PreparedMessage, *message.Msg, uint32, bytes.Buffer) {
	t.Helper()

	ctx := context.Background()
	prepared, err := stager.rawMessage(ctx, uuid.NewV7(), time.Time{}, nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })

	stored, err := message.New(prepared.Message, nil)
	require.NoError(t, err)

	renderer := NewRenderer(blobs, stager.codec)
	opts := WriteOptions{Specifier: PartHeader | PartBody}
	size, err := renderer.PartSize(ctx, stored, message.EmptyPath(), opts)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, renderer.WritePart(ctx, stored, message.EmptyPath(), &out, opts))

	return prepared, stored, size, out
}

// TestStagerMultipartCloseDelimiterBareClose pins the shape that broke the
// PartSize/WritePart contract: an inner frame's close delimiter claims the line
// break that would have preceded the outer frame's close delimiter, so the outer
// close delimiter arrives with no leading CRLF. The recorded size must describe
// those bytes and the render must emit exactly them.
func TestStagerMultipartCloseDelimiterBareClose(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\n" +
		"Content-Type: multipart/alternative; boundary=i\r\n\r\n" +
		"--i\r\nContent-Type: text/plain\r\n\r\nbody\r\n--i--\r\n" +
		"--o--\r\n"
	require.Len(t, raw, 154, "the fixture is the reported 154-byte reproduction")

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	inner := partAtPath(t, prepared.Message, message.Path{1})

	require.Equal(t, uint32(154), size, "PartSize is the literal length WritePart is held to")
	require.Equal(t, uint32(len(raw)), stored.TotalSize, "the parts must partition the input")
	require.Equal(t, uint32(len(raw)), prepared.Message.Parts[0].Content.TotalSize()+
		prepared.Message.Parts[1].Content.TotalSize()+
		prepared.Message.Parts[2].Content.TotalSize(),
		"the root's own total covers only its framing, the children carry the rest")
	require.Equal(t, []byte("--o--\r\n"), root.Content.CloseDelimiter,
		"the outer close delimiter lost its leading CRLF to the inner frame")
	require.Equal(t, []byte("\r\n--i--\r\n"), inner.Content.CloseDelimiter,
		"the inner close delimiter owns the leading CRLF")

	require.Equal(t, len(raw), out.Len(), "WritePart must emit exactly the recorded size")
	require.Equal(t, raw, out.String(), "the render must be lossless")
}

// TestStagerMultipartCloseDelimiterNoParts pins a frame that closes before it
// has any part: the recorded close delimiter is the only exact reproduction, so
// nothing may be synthesised in front of it.
func TestStagerMultipartCloseDelimiterNoParts(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n--o--\r\n"
	require.Len(t, raw, 52)

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Equal(t, uint32(len(raw)), stored.TotalSize)
	require.Equal(t, uint32(52), size)
	require.Equal(t, []byte("--o--\r\n"), root.Content.CloseDelimiter)
	require.Equal(t, len(raw), out.Len())
	require.Equal(t, raw, out.String())
}

// TestStagerMultipartCloseDelimiterTransportPadding pins that transport padding
// after the closing "--" survives storage and rendering untouched.
func TestStagerMultipartCloseDelimiterTransportPadding(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\nContent-Type: text/plain\r\n\r\nbody\r\n--o--   \r\n"

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Equal(t, uint32(len(raw)), stored.TotalSize)
	require.Equal(t, uint32(len(raw)), size)
	require.Equal(t, []byte("\r\n--o--   \r\n"), root.Content.CloseDelimiter,
		"the recorded delimiter includes its leading line break and padding")
	require.Equal(t, len(raw), out.Len())
	require.Equal(t, raw, out.String())
}

// TestStagerMultipartCloseDelimiterConformant pins that a message whose close
// delimiter already carried its own leading CRLF is unaffected: the replay
// writes the same bytes a synthesized close line would have written.
func TestStagerMultipartCloseDelimiterConformant(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := strings.ReplaceAll(testutils.MessageMultipart, "\n", "\r\n")

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Equal(t, uint32(len(raw)), stored.TotalSize)
	require.Equal(t, uint32(len(raw)), size)
	require.Equal(t, []byte("\r\n--foo bar--\r\n"), root.Content.CloseDelimiter)
	require.Equal(t, raw, out.String(), "a conformant message must stay byte-identical")
}

// TestStagerMultipartCloseDelimiterTruncated pins that a frame that never
// reached a close delimiter records none, so the truncated frame is replayed as
// truncated with no synthesized close line.
func TestStagerMultipartCloseDelimiterTruncated(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\nContent-Type: text/plain\r\n\r\nbody"

	prepared, _, size, out := stageAndRender(t, stager, blobs, raw)

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Nil(t, root.Content.CloseDelimiter)
	require.Equal(t, uint32(len(raw)), size,
		"the recorded size describes only the bytes the input delivered")
	require.Equal(t, raw, out.String(),
		"a truncated frame is replayed as truncated, with no synthesized close line")
	require.Equal(t, uint32(out.Len()), size, "reported size matches rendered length")
}

// bareInteriorRaw is the text + multipart/alternative + attachment shape whose
// sibling after the nested frame is introduced by a BARE delimiter: the inner
// frame's close delimiter claimed the CRLF that would otherwise lead it.
func bareInteriorRaw() string {
	return "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\n" +
		"Content-Type: text/plain\r\n\r\n" +
		"x\r\n" +
		"--o\r\n" +
		"Content-Type: multipart/alternative; boundary=i\r\n\r\n" +
		"--i\r\nContent-Type: text/plain\r\n\r\na\r\n" +
		"--i\r\nContent-Type: text/html\r\n\r\n<p>h</p>\r\n" +
		"--i--\r\n" +
		"--o\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment\r\n\r\n" +
		"Z\r\n" +
		"--o--\r\n"
}

// TestStagerMultipartBareInteriorDelimiter pins the reported interior-delimiter
// bug: the sibling after a nested frame is introduced by a bare delimiter, so a
// synthesised "\r\n--boundary\r\n" would emit two bytes the input never had and
// the FETCH fails with "wrote too many bytes". Every delimiter is stored on the
// child it introduces, so the render replays them verbatim.
func TestStagerMultipartBareInteriorDelimiter(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := bareInteriorRaw()
	require.Len(t, raw, 312, "the fixture is the three-part shape under test")

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	inner := partAtPath(t, prepared.Message, message.Path{2})

	require.Equal(t, uint32(len(raw)), stored.TotalSize, "the parts must partition the input")
	require.Equal(t, uint32(len(raw)), size, "PartSize is the literal length WritePart is held to")
	require.Equal(t, len(raw), out.Len(), "WritePart must emit exactly the recorded size")
	require.Equal(t, raw, out.String(), "the render must be lossless")

	require.Empty(t, root.Content.OpenDelimiter,
		"the root is not introduced by a delimiter")
	require.Equal(t, []byte("--o\r\n"), partAtPath(t, prepared.Message, message.Path{1}).Content.OpenDelimiter,
		"the first delimiter is bare: its line break is not in any prologue")
	require.Equal(t, []byte("\r\n--o\r\n"), inner.Content.OpenDelimiter,
		"the alternative is introduced by a delimiter with its own leading line break")
	require.Equal(t, []byte("\r\n--i\r\n"), partAtPath(t, prepared.Message, message.Path{2, 2}).Content.OpenDelimiter,
		"every nested child carries its own delimiter")
	require.Equal(t, []byte("--o\r\n"), partAtPath(t, prepared.Message, message.Path{3}).Content.OpenDelimiter,
		"the bare interior delimiter is recorded verbatim, with no line break")
}

// paddingInteriorRaw puts transport padding on the delimiter that introduces the
// second child.
func paddingInteriorRaw() string {
	return "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\nContent-Type: text/plain\r\n\r\none\r\n" +
		"--o \t \r\nContent-Type: text/plain\r\n\r\ntwo\r\n" +
		"--o--\r\n"
}

// TestStagerMultipartPaddingInteriorDelimiter pins that transport padding on an
// interior delimiter survives: a synthesised line drops it, which makes the
// render shorter than the recorded size and fails the FETCH with "wrote too few
// bytes".
func TestStagerMultipartPaddingInteriorDelimiter(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := paddingInteriorRaw()
	require.Len(t, raw, 131, "the fixture carries the padded delimiter under test")

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	second := partAtPath(t, prepared.Message, message.Path{2})
	require.Equal(t, []byte("\r\n--o \t \r\n"), second.Content.OpenDelimiter,
		"the padding is part of the delimiter the child owns")
	require.Equal(t, uint32(len(raw)), stored.TotalSize)
	require.Equal(t, uint32(len(raw)), size, "PartSize must equal the rendered length")
	require.Equal(t, len(raw), out.Len())
	require.Equal(t, raw, out.String(), "a padded interior delimiter must round-trip")
}

// TestStagerMultipartPhantomChild pins a multipart whose input ends immediately
// after an opening delimiter: the delimiter introduced no child, so no part may
// be recorded for it. The delimiter bytes were still consumed, so they stay in
// the parent and render replays them.
func TestStagerMultipartPhantomChild(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\npro\r\n--o\r\n"
	require.Len(t, raw, 55, "the fixture is the reported 55-byte shape")

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	require.Len(t, prepared.Message.Parts, 1, "no phantom child may be stored")
	root := partAtPath(t, prepared.Message, message.EmptyPath())
	require.Equal(t, []byte("\r\n--o\r\n"), root.Content.TrailingDelimiter,
		"the consumed delimiter is kept even though it introduced no child")
	require.Equal(t, uint32(len(raw)), stored.TotalSize, "the parts must partition the input")
	require.Equal(t, uint32(len(raw)), size)
	require.Equal(t, len(raw), out.Len())
	require.Equal(t, raw, out.String(), "the trailing delimiter is replayed")
}
