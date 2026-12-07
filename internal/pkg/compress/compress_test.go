package compress_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
)

func TestZeroInfoMarshalsToEmptyObject(t *testing.T) {
	b, err := json.Marshal(compress.Info{})
	require.NoError(t, err)
	require.Equal(t, `{}`, string(b))
}

func TestRoundTrip(t *testing.T) {
	inputs := map[string][]byte{
		"nil":           nil,
		"single byte":   []byte("a"),
		"8KiB of x":     bytes.Repeat([]byte("x"), 8*1024),
		"4MiB repeated": bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog. "), 4*1024*1024/44),
		"64KiB random":  randomBytes(t, 64*1024),
	}

	for _, alg := range []compress.Algorithm{compress.AlgorithmZstd, compress.AlgorithmLZW} {
		t.Run(string(alg), func(t *testing.T) {
			codec, err := compress.New(compress.Config{Algorithm: alg})
			require.NoError(t, err)

			for name, in := range inputs {
				t.Run(name, func(t *testing.T) {
					var encoded bytes.Buffer
					w, err := codec.Write(&encoded)
					require.NoError(t, err)

					_, err = w.Write(in)
					require.NoError(t, err)
					require.NoError(t, w.Close())

					require.NotEqual(t, in, encoded.Bytes(),
						"encoded form must differ from the plaintext")

					r, err := codec.Read(codec.Info(), bytes.NewReader(encoded.Bytes()))
					require.NoError(t, err)

					got, err := io.ReadAll(r)
					require.NoError(t, err)
					require.NoError(t, r.Close())
					// Content equality: a streaming Write of nothing still
					// consumes the empty input into a frame, so ReadAll yields
					// an empty non-nil slice.
					require.Truef(t, bytes.Equal(in, got),
						"round trip mismatch: wrote %d bytes, read %d bytes", len(in), len(got))
				})
			}
		})
	}
}

func TestNonePassesThrough(t *testing.T) {
	codec, err := compress.New(compress.Config{Algorithm: compress.AlgorithmNone})
	require.NoError(t, err)
	require.Equal(t, compress.Info{}, codec.Info())

	in := []byte("a part body stored verbatim")
	encoded, err := codec.WriteBytes(in)
	require.NoError(t, err)
	require.Equal(t, in, encoded)

	got, err := codec.ReadBytes(compress.Info{}, encoded)
	require.NoError(t, err)
	require.Equal(t, in, got)
}

func TestUnknownAlgorithmRejected(t *testing.T) {
	_, err := compress.New(compress.Config{Algorithm: "brotli"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "brotli")
}

func TestInvalidDictionaryRejected(t *testing.T) {
	_, err := compress.New(compress.Config{
		Algorithm: compress.AlgorithmZstd,
		ZstdDicts: [][]byte{{1, 2, 3}},
	})
	require.Error(t, err)
}

func TestWrongAlgorithmOnReadIsAnError(t *testing.T) {
	codec, err := compress.New(compress.Config{Algorithm: compress.AlgorithmZstd})
	require.NoError(t, err)

	encoded, err := codec.WriteBytes(bytes.Repeat([]byte("compressed with zstd, not lzw. "), 4096))
	require.NoError(t, err)

	_, err = codec.ReadBytes(compress.Info{Algorithm: compress.AlgorithmLZW}, encoded)
	require.Error(t, err)

	// An algorithm this codec does not implement at all is rejected by name
	// instead of being handed to a decoder as garbage.
	_, err = codec.ReadBytes(compress.Info{Algorithm: "brotli"}, encoded)
	require.ErrorContains(t, err, "unsupported algorithm")
	require.ErrorContains(t, err, "brotli")
}

// TestStreamWriteCoveredByMultipleWrites checks the streaming path the
// external-blob store uses: the encoder sees many Write calls before Close.
func TestStreamWriteCoveredByMultipleWrites(t *testing.T) {
	for name, alg := range map[string]compress.Algorithm{
		"zstd": compress.AlgorithmZstd,
		"lzw":  compress.AlgorithmLZW,
	} {
		t.Run(name, func(t *testing.T) {
			codec, err := compress.New(compress.Config{Algorithm: alg})
			require.NoError(t, err)

			full := bytes.Repeat([]byte("fragmented writes must concatenate. "), 1024)

			var encoded bytes.Buffer

			w, err := codec.Write(&encoded)
			require.NoError(t, err)

			for off := 0; off < len(full); off += 1000 {
				end := min(off+1000, len(full))
				_, err = w.Write(full[off:end])
				require.NoError(t, err)
			}
			require.NoError(t, w.Close())

			r, err := codec.Read(codec.Info(), bytes.NewReader(encoded.Bytes()))
			require.NoError(t, err)

			got, err := io.ReadAll(r)
			require.NoError(t, err)
			require.NoError(t, r.Close())
			require.Equal(t, full, got)
		})
	}
}

func TestDisabledCodecStillDecodes(t *testing.T) {
	dicts := [][]byte{buildTestDict(t, 1, testCorpus("alpha"))}

	writer, err := compress.New(compress.Config{
		Algorithm: compress.AlgorithmZstd,
		ZstdDicts: dicts,
	})
	require.NoError(t, err)

	plain := testCorpus("alpha")[0]
	encoded, err := writer.WriteBytes(plain)
	require.NoError(t, err)

	reader, err := compress.New(compress.Config{
		Algorithm: compress.AlgorithmNone,
		ZstdDicts: dicts,
	})
	require.NoError(t, err)
	require.Equal(t, compress.Info{}, reader.Info())

	got, err := reader.ReadBytes(writer.Info(), encoded)
	require.NoError(t, err)
	require.Equal(t, plain, got)
}

func TestDictionaryAddOnly(t *testing.T) {
	dictA := buildTestDict(t, 1, testCorpus("alpha"))
	dictB := buildTestDict(t, 2, testCorpus("beta"))

	writer, err := compress.New(compress.Config{
		Algorithm: compress.AlgorithmZstd,
		ZstdDicts: [][]byte{dictA},
	})
	require.NoError(t, err)

	plain := testCorpus("alpha")[0]
	encoded, err := writer.WriteBytes(plain)
	require.NoError(t, err)

	// A later configuration that still carries dictA plus a new dictB must
	// decode what the dictA-only codec produced.
	reader, err := compress.New(compress.Config{
		Algorithm: compress.AlgorithmNone,
		ZstdDicts: [][]byte{dictA, dictB},
	})
	require.NoError(t, err)

	got, err := reader.ReadBytes(writer.Info(), encoded)
	require.NoError(t, err)
	require.Equal(t, plain, got)

	// The dictionary is not optional: the same frame without it is undecodable.
	noDict, err := compress.New(compress.Config{Algorithm: compress.AlgorithmNone})
	require.NoError(t, err)
	_, err = noDict.ReadBytes(writer.Info(), encoded)
	require.Error(t, err)
}

// TestEmptyInputStoresNoFrame pins the write-side passthrough: a zero-length
// body must not grow into a compressed frame, and decoding it back yields an
// empty body for every algorithm.
func TestEmptyInputStoresNoFrame(t *testing.T) {
	for name, alg := range map[string]compress.Algorithm{
		"none": compress.AlgorithmNone,
		"zstd": compress.AlgorithmZstd,
		"lzw":  compress.AlgorithmLZW,
	} {
		t.Run(name, func(t *testing.T) {
			codec, err := compress.New(compress.Config{Algorithm: alg})
			require.NoError(t, err)

			encoded, err := codec.WriteBytes(nil)
			require.NoError(t, err)
			require.Empty(t, encoded)

			got, err := codec.ReadBytes(codec.Info(), encoded)
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

// TestUseAfterClose is an error, not a panic: the wrappers are reachable
// through io.Copy and deferred closes.
func TestUseAfterClose(t *testing.T) {
	codec, err := compress.New(compress.Config{Algorithm: compress.AlgorithmZstd})
	require.NoError(t, err)

	var encoded bytes.Buffer

	w, err := codec.Write(&encoded)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	_, err = w.Write([]byte("late"))
	require.Error(t, err)

	plain := []byte("read after close")
	stored, err := codec.WriteBytes(plain)
	require.NoError(t, err)

	r, err := codec.Read(codec.Info(), bytes.NewReader(stored))
	require.NoError(t, err)
	require.NoError(t, r.Close())

	_, err = r.Read(make([]byte, 8))
	require.Error(t, err)

	// Closing twice is a no-op, so a deferred close after an explicit one is
	// harmless.
	require.NoError(t, w.Close())
	require.NoError(t, r.Close())
}

// TestConcurrentUse verifies the codec pools never block a burst of callers
// larger than the pool itself.
func TestConcurrentUse(t *testing.T) {
	codec, err := compress.New(compress.Config{Algorithm: compress.AlgorithmZstd})
	require.NoError(t, err)

	const workers = 32

	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			in := bytes.Repeat([]byte(fmt.Sprintf("worker %d payload. ", i)), 512)

			encoded, err := codec.WriteBytes(in)
			assert.NoError(t, err)

			got, err := codec.ReadBytes(codec.Info(), encoded)
			assert.NoError(t, err)
			assert.Equal(t, in, got)
		}(i)
	}

	wg.Wait()
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()

	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)

	return b
}

// testCorpus returns text resembling mail headers and bodies, so a trained
// dictionary has real sequences to encode.
func testCorpus(prefix string) [][]byte {
	words := []string{
		"meeting", "report", "invoice", "attachment", "deadline", "project",
		"customer", "shipment", "payment", "reminder", "schedule", "review",
		"budget", "quarter", "department", "proposal", "estimate", "contract",
		"supplier", "delivery", "warehouse", "inventory", "order",
	}

	out := make([][]byte, 128)

	for i := range out {
		var b bytes.Buffer

		fmt.Fprintf(&b, "From: %s%d@example.com\r\nTo: team%d@example.com\r\nSubject: ", prefix, i, i%17)
		for j := 0; j < 8; j++ {
			fmt.Fprintf(&b, "%s ", words[(i*7+j*3)%len(words)])
		}
		b.WriteString("\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
		for j := 0; j < 40; j++ {
			fmt.Fprintf(&b, "%s ", words[(i*11+j)%len(words)])
		}
		b.WriteString("\r\n")

		out[i] = b.Bytes()
	}

	return out
}

// buildTestDict trains a zstd dictionary at build time; no binary fixture is
// checked in.
func buildTestDict(t *testing.T, id uint32, contents [][]byte) []byte {
	t.Helper()

	// BuildDict needs a history (>= 8 bytes) for the dictionary content and
	// the repeat offsets. Keep it small: it is what ends up in the dictionary.
	hist := bytes.Join(contents, nil)
	if len(hist) > 4096 {
		hist = hist[len(hist)-4096:]
	}

	dict, err := zstd.BuildDict(zstd.BuildDictOptions{
		ID:       id,
		Contents: contents,
		History:  hist,
	})
	require.NoError(t, err)
	require.NotEmpty(t, dict)

	return dict
}
