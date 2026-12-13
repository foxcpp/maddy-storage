package body

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/go-mimeiter"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/stretchr/testify/require"
)

// nestedMultipartRaw builds n multipart frames nested inside one another, the
// innermost being empty. The root message header is not counted: frame i is
// addressed as path 1.1…(i dots)…, so a message with n frames has a deepest
// path of length n-1.
func nestedMultipartRaw(n int) string {
	var b strings.Builder
	b.WriteString("Content-Type: multipart/mixed; boundary=b0\r\n\r\n")
	for i := range n {
		if i == n-1 {
			// The innermost frame has no parts: it closes immediately.
			fmt.Fprintf(&b, "--b%d--\r\n", i)
			continue
		}
		fmt.Fprintf(&b, "--b%d\r\nContent-Type: multipart/mixed; boundary=b%d\r\n\r\n", i, i+1)
	}
	return b.String()
}

// TestStagerNestingBoundary pins the exact depth the stager accepts. The library
// is given one frame more than the path guard allows because it counts the root
// frame, so the boundary has to be asserted through the error the caller sees:
// ErrTooManyNestedParts, never the library's own ErrTooDeepMultipart.
func TestStagerNestingBoundary(t *testing.T) {
	const maxPartNesting = 10

	cases := []struct {
		name   string
		frames int
		ok     bool
	}{
		{name: "at the limit", frames: maxPartNesting + 1, ok: true},
		{name: "past the limit", frames: maxPartNesting + 2, ok: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)

			raw := nestedMultipartRaw(tc.frames)
			prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
				time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})

			if tc.ok {
				require.NoError(t, err, "%d frames must be stored", tc.frames)
				t.Cleanup(func() { _ = prepared.Close() })
				require.Len(t, prepared.Message.Parts, tc.frames,
					"every frame is a part of its own")
				return
			}

			require.ErrorIs(t, err, ErrTooManyNestedParts,
				"the path guard, not the iterator, reports excessive nesting")
			require.NotErrorIs(t, err, mimeiter.ErrTooDeepMultipart,
				"the library budget must never be the one that fires")
		})
	}
}

// TestStagerHeaderlessChildPart pins that a multipart child with no header at
// all — the body begins with the blank line that terminates the (empty) header
// block — is stored with an empty header rather than rejected. RFC 2046 §5.1
// permits a body part with no header fields.
func TestStagerHeaderlessChildPart(t *testing.T) {
	stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\n" +
		"\r\n" +
		"body with no header\r\n" +
		"--o--\r\n"

	prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
		time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
	require.NoError(t, err, "a headerless child is legal and must be stored")
	t.Cleanup(func() { _ = prepared.Close() })

	require.Len(t, prepared.Message.Parts, 2, "the root and the headerless child")
	child := partAtPath(t, prepared.Message, message.Path{1})
	require.Equal(t, uint32(len("\r\n")), child.Content.HeaderSize,
		"an absent header block is stored as its terminating blank line")
	require.Equal(t, int64(1), child.Content.HeaderLines)
	require.Equal(t, uint32(len("body with no header")), child.Content.ContentSize,
		"the body is everything after the blank line")
	require.Equal(t, "text/plain", child.Content.Type,
		"a part with no Content-Type defaults to text/plain")

	msg, err := message.New(prepared.Message, nil)
	require.NoError(t, err)
	require.Equal(t, uint32(len(raw)), msg.TotalSize, "the parts must partition the input")
}

// TestStagerChildHeaderOverLimit pins the 1 MiB header block cap the iterator
// enforces by default. A child whose header block exceeds it cannot be parsed,
// so the message goes to the raw fallback as one opaque, byte-identical part.
// Nothing may be silently truncated: the whole input must survive.
func TestStagerChildHeaderOverLimit(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	// The default WithMaxHeaderSize is 1 MiB; the header is ten bytes past it.
	oversized := "Content-Type: text/plain\r\n" +
		"X-Padding: " + strings.Repeat("a", 1<<20) + "\r\n" +
		"\r\nbody\r\n"
	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\n" + oversized +
		"--o--\r\n"

	prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
		time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
	require.NoError(t, err, "an oversized child header must still be storable")
	t.Cleanup(func() { _ = prepared.Close() })

	require.Len(t, prepared.Message.Parts, 1,
		"the raw fallback stores exactly one opaque part")
	part := partAtPath(t, prepared.Message, message.Path{1})
	require.Zero(t, part.Content.HeaderSize, "the opaque part has no parsed header")
	require.Equal(t, uint32(len(raw)), part.Content.ContentSize,
		"the raw part holds the whole input, so nothing was truncated")
	// The part is above the inline limit, so its bytes live in the blob store.
	require.NotEmpty(t, part.ExternalID)
	stored := readStoreBlob(t, blobs, part.ExternalID)
	require.Len(t, stored, len(raw), "the stored blob must hold the whole input, not a truncated header")
	require.Equal(t, raw, stored, "the stored octets must be byte-identical to the input")
}

// TestStagerDelimiterTooLongEndsChildList pins that a delimiter line past the
// supported maximum ends the multipart's child list instead of failing the
// write. The children parsed before the line are kept, and with the default
// configuration the message is not reduced to a single raw part.
func TestStagerDelimiterTooLongEndsChildList(t *testing.T) {
	// 5000 bytes of transport padding is well past the iterator's 4096-byte
	// delimiter-line limit.
	padding := strings.Repeat(" ", 5000)

	raw := "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\nContent-Type: text/plain\r\n\r\nfirst\r\n" +
		"--o" + padding + "\r\nContent-Type: text/plain\r\n\r\nsecond\r\n" +
		"--o--\r\n"

	t.Run("default config keeps the tree", func(t *testing.T) {
		stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

		prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
			time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
		require.NoError(t, err, "a delimiter line the iterator cannot read ends the list, not the write")
		t.Cleanup(func() { _ = prepared.Close() })

		require.Greater(t, len(prepared.Message.Parts), 1,
			"the message must not be reduced to a single raw part")
		require.Len(t, prepared.Message.Parts, 2, "the root and the first child are kept")

		root := partAtPath(t, prepared.Message, message.EmptyPath())
		child := partAtPath(t, prepared.Message, message.Path{1})
		require.Equal(t, uint32(len("first")), child.Content.ContentSize,
			"the child parsed before the broken delimiter is stored whole")
		require.Nil(t, root.Content.CloseDelimiter,
			"a frame that never reached a close delimiter records none")

		// The render describes exactly the bytes that were kept: the fault is not
		// silently swallowed into a size the output cannot reproduce.
		stored, err := message.New(prepared.Message, nil)
		require.NoError(t, err)
		renderer := NewRenderer(blobs, stager.codec)
		size, err := renderer.PartSize(context.Background(), stored, message.EmptyPath(),
			WriteOptions{Specifier: PartHeader | PartBody})
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, renderer.WritePart(context.Background(), stored, message.EmptyPath(),
			&out, WriteOptions{Specifier: PartHeader | PartBody}))
		require.Equal(t, int(size), out.Len(), "PartSize and WritePart must agree")
		require.True(t, strings.HasPrefix(out.String(), "Content-Type: multipart/mixed; boundary=o\r\n\r\n--o\r\n"),
			"the kept framing renders unchanged")
		require.True(t, strings.HasSuffix(out.String(), "first"),
			"the child parsed before the fault is rendered")
	})

	t.Run("raw fallback disabled still succeeds", func(t *testing.T) {
		stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)

		prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
			time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
		require.NoError(t, err,
			"the child list ends at the fault, so the write never reaches the raw fallback")
		t.Cleanup(func() { _ = prepared.Close() })

		require.Len(t, prepared.Message.Parts, 2, "the same tree is stored with the fallback off")
	})
}

// TestContainerUnsupportedEncoding pins the predicate that decides whether a
// container's declared encoding hides its delimiters.
func TestContainerUnsupportedEncoding(t *testing.T) {
	header := func(key, value string) textproto.Header {
		var h textproto.Header
		h.Set(key, value)
		return h
	}

	cases := []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "7bit", want: false},
		{value: "8bit", want: false},
		{value: "binary", want: false},
		{value: "  Binary  ", want: false},
		{value: "8BIT", want: false},
		{value: "base64", want: true},
		{value: "Base64", want: true},
		{value: "quoted-printable", want: true},
		{value: "x-uuencode", want: true},
		{value: "garbage", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			require.Equal(t, tc.want, containerUnsupportedEncoding(header("Content-Transfer-Encoding", tc.value)))
		})
	}

	t.Run("absent", func(t *testing.T) {
		require.False(t, containerUnsupportedEncoding(textproto.Header{}))
	})
}
