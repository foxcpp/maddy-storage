package body

import (
	"bytes"
	"context"
	"io"
	"testing"
	"uuid"

	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/stretchr/testify/require"
)

// testEncoding is the content transfer encoding of every part built here; the
// renderer's read path ignores it.
const testEncoding = "7bit"

// compressBytes encodes plain with codec, producing the stored form of a part.
func compressBytes(t *testing.T, codec *compress.Codec, plain []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	cw, err := codec.Write(&buf)
	require.NoError(t, err)
	_, err = cw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, cw.Close())

	return buf.Bytes()
}

func readAllFrom(t *testing.T, r *Renderer, part *message.Part) []byte {
	t.Helper()

	rc, err := r.Open(context.Background(), part)
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()

	got, err := io.ReadAll(rc)
	require.NoError(t, err)

	return got
}

// TestRendererOpenDecodesInlineAndExternalParts pins the read path for the two
// places a part body can live. Stored bodies are compressed, so a renderer that
// handed back the raw bytes would make every compressed FETCH return garbage.
func TestRendererOpenDecodesInlineAndExternalParts(t *testing.T) {
	codec, err := compress.New(compress.Config{Algorithm: compress.AlgorithmZstd})
	require.NoError(t, err)

	inlinePlain := []byte("inline body, compressed")
	externalPlain := []byte("external blob body, compressed")

	externalBlob := compressBytes(t, codec, externalPlain)
	blobs := storememory.New()
	w, err := blobs.Create(context.Background(), "external")
	require.NoError(t, err)
	_, err = w.Write(externalBlob)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	r := NewRenderer(blobs, codec)

	inlinePart := &message.Part{
		ID:          uuid.NewV7(),
		Path:        message.Path{1},
		Content:     &message.ContentPartData{Encoding: testEncoding},
		Inline:      compressBytes(t, codec, inlinePlain),
		Compression: codec.Info(),
	}
	require.Equal(t, inlinePlain, readAllFrom(t, r, inlinePart))

	externalPart := &message.Part{
		ID:             uuid.NewV7(),
		Path:           message.Path{2},
		Content:        &message.ContentPartData{Encoding: testEncoding},
		ExternalBlobID: "external",
		Compression:    codec.Info(),
	}
	require.Equal(t, externalPlain, readAllFrom(t, r, externalPart))

	uncompressed := &message.Part{
		ID:      uuid.NewV7(),
		Path:    message.Path{3},
		Content: &message.ContentPartData{Encoding: testEncoding},
		Inline:  []byte("stored verbatim"),
	}
	require.Equal(t, []byte("stored verbatim"), readAllFrom(t, r, uncompressed))
}
