package body

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/stretchr/testify/require"
)

// closeTrackingStore remembers every reader handed out by Open so a test can
// assert the read path releases it. storememory.Open returns an io.NopCloser,
// so nothing is released by Close there; a real store backs it with a
// descriptor, and the regression this guards against leaks exactly that.
type closeTrackingStore struct {
	*storememory.Store

	mu      sync.Mutex
	readers []*closeTrackingReader
}

func (s *closeTrackingStore) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	r, err := s.Store.Open(ctx, path)
	if err != nil {
		return nil, err
	}

	tr := &closeTrackingReader{ReadCloser: r}

	s.mu.Lock()
	s.readers = append(s.readers, tr)
	s.mu.Unlock()

	return tr, nil
}

func (s *closeTrackingStore) opened() []*closeTrackingReader {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]*closeTrackingReader, len(s.readers))
	copy(out, s.readers)
	return out
}

type closeTrackingReader struct {
	io.ReadCloser

	mu     sync.Mutex
	closed int
}

func (r *closeTrackingReader) Close() error {
	r.mu.Lock()
	r.closed++
	r.mu.Unlock()

	return r.ReadCloser.Close()
}

func (r *closeTrackingReader) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.closed
}

// trackingStager builds a stager and a renderer that share one codec and read
// their blobs through store. It also returns the codec so a caller can build a
// renderer over a different configuration.
func trackingStager(t *testing.T, codecCfg compress.Config) (*Stager, *Renderer, *closeTrackingStore, *compress.Codec) {
	t.Helper()

	store := &closeTrackingStore{Store: storememory.New()}
	temp := storememory.New()
	codec, err := compress.New(codecCfg)
	require.NoError(t, err)
	svc, err := dedup.New(dedup.Config{}, store, temp)
	require.NoError(t, err)

	stager := NewStager(Config{}, store, temp, lockmemory.New(), codec, svc, nil)
	return stager, NewRenderer(store, codec), store, codec
}

// multipartRawWithAttachment builds a multipart/mixed whose attachment part is
// att. An attachment above the inline limit is stored externally.
func multipartRawWithAttachment(att string) string {
	return "From: a@example.com\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=a.bin\r\n" +
		"\r\n" +
		att + "\r\n" +
		"--xyz--\r\n"
}

// stageRaw stages raw through stager and returns the persisted shape of the
// message as the reader side sees it.
func stageRaw(t *testing.T, stager *Stager, raw string) *message.Msg {
	t.Helper()

	ctx := context.Background()
	prepared, err := stager.rawMessage(ctx, uuid.NewV7(), time.Time{}, nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })

	msg, err := message.New(prepared.Message, nil)
	require.NoError(t, err)
	return msg
}

// TestRendererOpenClosesExternalBlob pins the read path's only resource
// release: reading an externally stored part must close the reader the blob
// store handed out. Dropping the Close leaks one descriptor per FETCH on the
// production-hot path, and every other assertion in this package still passes.
func TestRendererOpenClosesExternalBlob(t *testing.T) {
	for _, alg := range []compress.Algorithm{compress.AlgorithmNone, compress.AlgorithmZstd, compress.AlgorithmLZW} {
		t.Run(algName(alg), func(t *testing.T) {
			stager, renderer, store, _ := trackingStager(t, compress.Config{Algorithm: alg})
			msg := stageRaw(t, stager, multipartRawWithAttachment(strings.Repeat("body line for close test\r\n", 1000)))

			part := msgPartAtPath(t, msg, message.Path{2})
			require.NotEmpty(t, part.ExternalBlobID, "the attachment must be external for this test to mean anything")

			rc, err := renderer.Open(context.Background(), part)
			require.NoError(t, err)
			_, err = io.Copy(io.Discard, rc)
			require.NoError(t, err)
			require.NoError(t, rc.Close())

			opened := store.opened()
			require.NotEmpty(t, opened, "the read must open the external blob")
			for i, r := range opened {
				require.Equal(t, 1, r.closeCount(), "open #%d of the external blob was not closed exactly once", i)
			}
		})
	}
}

// TestRendererOpenClosesBlobOnDecodeFailure covers the error arm: stored bytes
// that are not what Info claims must fail the read AND still release the blob
// reader.
func TestRendererOpenClosesBlobOnDecodeFailure(t *testing.T) {
	stager, renderer, store, _ := trackingStager(t, compress.Config{Algorithm: compress.AlgorithmZstd})
	msg := stageRaw(t, stager, multipartRawWithAttachment(strings.Repeat("corrupt me\r\n", 1000)))

	part := msgPartAtPath(t, msg, message.Path{2})
	require.NotEmpty(t, part.ExternalBlobID)

	// Corrupt the stored frame so decoding fails after the blob is opened.
	frame := []byte(readStoreBlob(t, store.Store, part.ExternalBlobID))
	require.Greater(t, len(frame), 8)
	frame[4] ^= 0xFF
	frame[5] ^= 0xFF
	store.Blobs[part.ExternalBlobID].Reset()
	_, _ = store.Blobs[part.ExternalBlobID].Write(frame)

	rc, err := renderer.Open(context.Background(), part)
	if err != nil {
		require.Nil(t, rc)
	} else {
		// The decoder may only fail once it is read.
		_, readErr := io.Copy(io.Discard, rc)
		require.Error(t, readErr, "corrupt data must not read as plaintext")
		require.NoError(t, rc.Close())
	}

	opened := store.opened()
	require.NotEmpty(t, opened, "the read must have opened the external blob")
	for i, r := range opened {
		require.Equal(t, 1, r.closeCount(),
			"open #%d of the external blob was not closed on the failure path", i)
	}
}

// TestRendererOpenClosesBlobOnUnknownAlgorithm covers the arm a corrupted frame
// does not reach: codec.Read fails up front only for an algorithm this build
// does not know, which is what a newer daemon's data looks like to an older
// one. The blob reader must be released before returning.
func TestRendererOpenClosesBlobOnUnknownAlgorithm(t *testing.T) {
	stager, renderer, store, _ := trackingStager(t, compress.Config{Algorithm: compress.AlgorithmZstd})
	msg := stageRaw(t, stager, multipartRawWithAttachment(strings.Repeat("body\r\n", 2000)))

	part := msgPartAtPath(t, msg, message.Path{2})
	require.NotEmpty(t, part.ExternalBlobID)

	// Claim an algorithm no build knows, as a future release might.
	part.Compression = compress.Info{Algorithm: "brotli"}

	rc, err := renderer.Open(context.Background(), part)
	require.Error(t, err, "an unknown algorithm must fail the read up front")
	require.Nil(t, rc)
	require.Contains(t, err.Error(), "brotli")

	opened := store.opened()
	require.NotEmpty(t, opened, "the read must have opened the external blob")
	for i, r := range opened {
		require.Equal(t, 1, r.closeCount(),
			"open #%d of the external blob was not closed on the unknown-algorithm path", i)
	}
}

// TestRendererDecodesRegardlessOfCodecConfig pins that the decoder is chosen
// from the stored Info alone: bytes written compressed must read back through a
// renderer built with compression disabled.
func TestRendererDecodesRegardlessOfCodecConfig(t *testing.T) {
	att := strings.Repeat("attachment payload that must survive the round trip\r\n", 200)
	stager, _, store, _ := trackingStager(t, compress.Config{Algorithm: compress.AlgorithmZstd})
	msg := stageRaw(t, stager, multipartRawWithAttachment(att))

	part := msgPartAtPath(t, msg, message.Path{2})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Compression,
		"precondition: the part was stored compressed")
	require.NotEqual(t, att, readStoreBlob(t, store.Store, part.ExternalBlobID),
		"precondition: the stored octets are compressed, not plaintext")

	codec, err := compress.New(compress.Config{})
	require.NoError(t, err)
	disabled := NewRenderer(store, codec)

	var out strings.Builder
	err = disabled.WritePart(context.Background(), msg, message.Path{2}, &out, WriteOptions{Specifier: PartBody})
	require.NoError(t, err)
	require.Equal(t, att, out.String(), "a disabled codec must still decode what it reads")
}

// TestRendererDecodeFailureIsAnError pins that a part whose stored Info does not
// describe its bytes fails the read instead of returning garbage or the raw
// stored octets.
func TestRendererDecodeFailureIsAnError(t *testing.T) {
	att := strings.Repeat("payload that will be read with the wrong algorithm\r\n", 200)
	stager, renderer, _, _ := trackingStager(t, compress.Config{Algorithm: compress.AlgorithmZstd})
	msg := stageRaw(t, stager, multipartRawWithAttachment(att))

	part := msgPartAtPath(t, msg, message.Path{2})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, part.Compression)

	// Claim the bytes are LZW while they are zstd frames. The decoder is chosen
	// by the stored Info alone, so the read must fail.
	part.Compression = compress.Info{Algorithm: compress.AlgorithmLZW}

	var out strings.Builder
	err := renderer.WritePart(context.Background(), msg, message.Path{2}, &out, WriteOptions{Specifier: PartBody})
	require.Error(t, err, "a decompression failure must be a read error")
	require.Empty(t, out.String(), "no bytes may be returned alongside the error")
	require.NotEqual(t, att, out.String(), "a failed decode must not fall back to the raw stored octets")
}

// TestRendererReadsLZWThroughDisabledCodec is what makes "switch the daemon
// off" safe for existing mail: LZW-stored parts must read through a renderer
// built with compression disabled.
func TestRendererReadsLZWThroughDisabledCodec(t *testing.T) {
	att := strings.Repeat("lzw stored payload read back with no codec\r\n", 200)
	stager, _, store, _ := trackingStager(t, compress.Config{Algorithm: compress.AlgorithmLZW})
	msg := stageRaw(t, stager, multipartRawWithAttachment(att))

	part := msgPartAtPath(t, msg, message.Path{2})
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmLZW}, part.Compression)

	codec, err := compress.New(compress.Config{})
	require.NoError(t, err)
	disabled := NewRenderer(store, codec)

	for _, p := range msg.Parts {
		var out strings.Builder
		err := disabled.WritePart(context.Background(), msg, p.Path, &out, WriteOptions{Specifier: PartBody})
		require.NoError(t, err, "part %v must decode with compression disabled", p.Path)
	}
}

// msgPartAtPath returns the persisted part at path, failing the test if the
// message has none.
func msgPartAtPath(t *testing.T, msg *message.Msg, path message.Path) *message.Part {
	t.Helper()

	for i := range msg.Parts {
		if msg.Parts[i].Path.Equals(path) {
			return &msg.Parts[i]
		}
	}
	require.FailNow(t, "message has no part at the given path")
	return nil
}

// algName renders an Algorithm for a subtest name; the empty AlgorithmNone has
// no printable form.
func algName(a compress.Algorithm) string {
	if a == compress.AlgorithmNone {
		return "none"
	}
	return string(a)
}

var _ blob.Store = (*closeTrackingStore)(nil)
