package repository_test

import (
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

func TestMessage_CompressInfoRoundTrip(t *testing.T) {
	f := newFixture(t)

	p := inlinePart(0, message.Path{1}, "hello")
	p.Compression = compress.Info{Algorithm: compress.AlgorithmZstd}
	want := f.store(withParts(p))

	got := f.get(want.ID)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, got.Parts[0].Compression)
	requireSameMsg(t, want, got)
}

func TestMessage_ZeroInfoRoundTrip(t *testing.T) {
	f := newFixture(t)

	// The stored form of the zero Info is exactly {}, so it matches the column
	// DEFAULT and a part without compression need not mention the column.
	zeroJSON, err := json.Marshal(compress.Info{})
	require.NoError(t, err)
	require.Equal(t, "{}", string(zeroJSON))

	p := inlinePart(0, message.Path{1}, "hello")
	require.Equal(t, compress.Info{}, p.Compression)
	want := f.store(withParts(p))

	got := f.get(want.ID)
	require.Equal(t, compress.Info{}, got.Parts[0].Compression)
	require.Equal(t, compress.AlgorithmNone, got.Parts[0].Compression.Algorithm)
	requireSameMsg(t, want, got)
}

// TestMessage_CompressInfoRoundTripEveryPart pins that Info is mapped per part
// rather than read from the first row only.
func TestMessage_CompressInfoRoundTripEveryPart(t *testing.T) {
	f := newFixture(t)

	plain := inlinePart(0, message.Path{1}, "plain")
	compressed := inlinePart(1, message.Path{2}, "compressed")
	compressed.Compression = compress.Info{Algorithm: compress.AlgorithmLZW}
	want := f.store(withParts(plain, compressed))

	got := f.get(want.ID)
	require.Len(t, got.Parts, 2)
	require.Equal(t, compress.Info{}, got.Parts[0].Compression)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmLZW}, got.Parts[1].Compression)
	requireSameMsg(t, want, got)
}
