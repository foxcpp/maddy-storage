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
// Nothing may be silently truncated: the whole input must survive, and the
// stored octets must stay retrievable through the whole-message fetch.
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
	part := partAtPath(t, prepared.Message, message.EmptyPath())
	require.True(t, part.Content.Raw, "the fallback part is a raw blob")
	require.True(t, part.Content.RawHeader, "the intact root header was recovered")
	// The root header parses, so it is recovered for metadata; the blob still
	// holds the whole input, so nothing was truncated.
	headerSize := uint32(strings.Index(raw, "\r\n\r\n") + 4)
	require.Equal(t, headerSize, part.Content.HeaderSize)
	require.Equal(t, uint32(len(raw))-headerSize, part.Content.ContentSize)
	// The part is above the inline limit, so its bytes live in the blob store.
	require.NotEmpty(t, part.ExternalID)
	stored := readStoreBlob(t, blobs, part.ExternalID)
	require.Len(t, stored, len(raw), "the stored blob must hold the whole input, not a truncated header")
	require.Equal(t, raw, stored, "the stored octets must be byte-identical to the input")

	msg, err := message.New(prepared.Message, nil)
	require.NoError(t, err)

	// The whole-message fetch must still find the bytes: a recovered raw part
	// serves its header block followed by its body, byte-identical to the input.
	renderer := NewRenderer(blobs, nil)
	const specifier = PartDefault
	size, err := renderer.PartSize(context.Background(), msg, message.EmptyPath(), WriteOptions{Specifier: specifier})
	require.NoError(t, err)
	require.Equal(t, uint32(len(raw)), size, "BODY[] must report the stored length")

	var out strings.Builder
	err = renderer.WritePart(context.Background(), msg, message.EmptyPath(), &out, WriteOptions{Specifier: specifier})
	require.NoError(t, err)
	require.Equal(t, raw, out.String(), "BODY[] must return the stored bytes")
	require.Equal(t, int(size), out.Len(), "the reported size must match what is written")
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

// digestBodyPartRaw builds a multipart/digest whose single body part carries
// headers verbatim and payload as its body. An empty headers string leaves the
// body part with no header fields at all, which is legal for RFC 2046 §5.1.5.
func digestBodyPartRaw(headers, payload string) string {
	return "From: a@example.com\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/digest; boundary=d\r\n" +
		"\r\n" +
		"--d\r\n" +
		headers +
		"\r\n" +
		payload + "\r\n" +
		"--d--\r\n"
}

const (
	mediaTypeTextPlain   = "text/plain"
	mediaTypeOctetStream = "application/octet-stream"
	// malformedMediaType has no subtype, so it fails to parse.
	malformedMediaType = "multipart/;"
)

// digestLeafHeaders is the header block of a digest body part that declares an
// explicit leaf type. RFC 2046 §5.1.5 lets that override the digest default, so
// the part is a leaf and its encoding is not restricted.
func digestLeafHeaders(contentType string) string {
	return "Content-Type: " + contentType + "\r\nContent-Transfer-Encoding: base64\r\n"
}

// TestStagerDigestBodyPartClassification pins that a multipart/digest body part
// is dispatched on its effective media type: the digest default applies only
// when the part declares no Content-Type, and an explicit Content-Type overrides
// it (RFC 2046 §5.1.5). The digest flag must not dispatch on its own, since a
// part with no Content-Type is an embedded message that an encoding would make
// unreadable, while a part with an explicit leaf type stays a leaf.
func TestStagerDigestBodyPartClassification(t *testing.T) {
	// base64("From: a@b\r\n\r\nbody\r\n"), the content a digest body part
	// without a Content-Type would hold once decoded.
	const encodedMessage = "RnJvbTogYUBiDQoNCmJvZHkNCg=="

	t.Run("no Content-Type with base64 is rejected as an encoded embedded message", func(t *testing.T) {
		raw := digestBodyPartRaw("Content-Transfer-Encoding: base64\r\n", encodedMessage)

		stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)
		_, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
			time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})

		var formatErr MessageFormatError
		require.ErrorAs(t, err, &formatErr,
			"the digest default makes the part an embedded message, so base64 is not permitted")
		require.Contains(t, formatErr.Error(), "base64",
			"the error must name the encoding that hid the embedded message")
	})

	t.Run("no Content-Type with quoted-printable is rejected", func(t *testing.T) {
		raw := digestBodyPartRaw("Content-Transfer-Encoding: quoted-printable\r\n", "From: a@b=0D=0A=0D=0Abody=0D=0A")

		stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)
		_, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
			time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})

		var formatErr MessageFormatError
		require.ErrorAs(t, err, &formatErr,
			"quoted-printable hides an embedded message's header just like base64 does")
		require.Contains(t, formatErr.Error(), "quoted-printable")
	})

	t.Run("no Content-Type falls back to one opaque part when raw storage is enabled", func(t *testing.T) {
		raw := digestBodyPartRaw("Content-Transfer-Encoding: base64\r\n", encodedMessage)

		stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)
		prepared := prepareMalformed(t, stager, uuid.NewV7(), time.Time{}, nil, raw)

		require.Len(t, prepared.Message.Parts, 1, "the raw fallback stores one opaque part")
		part := partAtPath(t, prepared.Message, message.EmptyPath())
		require.True(t, part.Content.RawHeader, "the intact root header was recovered")
		require.Equal(t, raw, string(part.InlineBlob),
			"the stored octets must be byte-identical to the input")
		headerSize := uint32(strings.Index(raw, "\r\n\r\n") + 4)
		require.Equal(t, headerSize, part.Content.HeaderSize)
		require.Equal(t, uint32(len(raw))-headerSize, part.Content.ContentSize)
	})

	t.Run("explicit text/plain is a leaf and may carry base64", func(t *testing.T) {
		const payload = "aGVsbG8="
		raw := digestBodyPartRaw(digestLeafHeaders(mediaTypeTextPlain), payload)

		stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)
		prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
			time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
		require.NoError(t, err,
			"an explicit Content-Type overrides the digest default, so the part is not an embedded message")
		t.Cleanup(func() { _ = prepared.Close() })

		child := partAtPath(t, prepared.Message, message.Path{1})
		require.Equal(t, mediaTypeTextPlain, child.Content.Type)
		require.True(t, child.Content.IsMIMEPart)
		require.Nil(t, child.Content.Nested,
			"a leaf has no parsed embedded message")
		require.Equal(t, uint32(len(payload)), child.Content.ContentSize,
			"the encoded body is stored as-is on a leaf")
	})

	t.Run("explicit image/png is a leaf with that type", func(t *testing.T) {
		const payload = "iVBORw0KGgo="
		raw := digestBodyPartRaw(digestLeafHeaders("image/png"), payload)

		stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)
		prepared, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
			time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = prepared.Close() })

		child := partAtPath(t, prepared.Message, message.Path{1})
		require.Equal(t, "image/png", child.Content.Type)
		require.Nil(t, child.Content.Nested)
	})

	t.Run("an encoded multipart child is still rejected", func(t *testing.T) {
		raw := "From: a@example.com\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=o\r\n" +
			"\r\n" +
			"--o\r\n" +
			"Content-Type: multipart/mixed; boundary=i\r\n" +
			"Content-Transfer-Encoding: base64\r\n" +
			"\r\n" +
			"aGVsbG8=\r\n" +
			"--o--\r\n"

		stager, _, _ := newTestStager(t, Config{DisableRawStore: true}, compress.Config{}, nil)
		_, err := stager.PrepareMessageBuffered(context.Background(), uuid.NewV7(),
			time.Time{}, nil, memoryBuffer{buf: *bytes.NewBufferString(raw), len: len(raw)})

		var formatErr MessageFormatError
		require.ErrorAs(t, err, &formatErr)
		require.Contains(t, formatErr.Error(),
			`Content-Transfer-Encoding "base64" is not permitted on a multipart or embedded message body`)
	})
}

// TestEffectiveMediaType pins the single source of the media type a part is
// stored and dispatched as. It must agree with what ContentPartData.Type
// records, so the classification and the stored metadata can never drift.
func TestEffectiveMediaType(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		absent      bool
		isInDigest  bool
		want        string
	}{
		{
			name:        "parametrised value yields the bare type",
			contentType: "text/html; charset=utf-8",
			want:        "text/html",
		},
		{
			name:        "no whitespace before the parameter",
			contentType: "text/html;charset=utf-8",
			want:        "text/html",
		},
		{
			name:        "case is preserved",
			contentType: "TEXT/Plain",
			want:        "TEXT/Plain",
		},
		{
			name:        "malformed value degrades to octet-stream",
			contentType: malformedMediaType,
			want:        mediaTypeOctetStream,
		},
		{
			name:        "malformed value in a digest is still octet-stream",
			contentType: malformedMediaType,
			isInDigest:  true,
			want:        mediaTypeOctetStream,
		},
		{
			name:   "absent outside a digest defaults to text/plain",
			absent: true,
			want:   mediaTypeTextPlain,
		},
		{
			name:       "absent inside a digest defaults to message/rfc822",
			absent:     true,
			isInDigest: true,
			want:       "message/rfc822",
		},
		{
			name:        "explicit type overrides the digest default",
			contentType: mediaTypeTextPlain,
			isInDigest:  true,
			want:        mediaTypeTextPlain,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var header textproto.Header
			if !tc.absent {
				header.Set("Content-Type", tc.contentType)
			}

			require.Equal(t, tc.want, effectiveMediaType(header, tc.isInDigest))
		})
	}
}
