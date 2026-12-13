package body

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// newTestIterator builds an iterator over raw and enters the given multipart
// frame, which is what storeMultipart does before handing the prologueReader a
// frame to read.
func newTestIterator(t *testing.T, raw, boundary string) *prologueReader {
	t.Helper()

	iter, err := newIterator(strings.NewReader(raw), 10)
	require.NoError(t, err)
	t.Cleanup(iter.Free)

	require.NoError(t, iter.EnterMultipart(boundary))
	return &prologueReader{iter: iter}
}

func TestPrologueReader(t *testing.T) {
	t.Run("prologue only", func(t *testing.T) {
		pr := newTestIterator(t, "prologue\r\n--b\r\n\r\nbody\r\n--b--\r\nepilogue", "b")

		got, err := io.ReadAll(pr)
		require.NoError(t, err)
		require.Equal(t, "prologue", string(got),
			"the reader serves the prologue and stops before the delimiter")

		pb, havePB, err := pr.partBegin()
		require.NoError(t, err)
		require.True(t, havePB)
		require.False(t, pb.Final)
		require.Equal(t, "\r\n--b\r\n", string(pb.RawDelimiter),
			"the delimiter belongs to the child it introduces, not to the prologue")
	})

	t.Run("empty prologue", func(t *testing.T) {
		pr := newTestIterator(t, "--b\r\n\r\nbody\r\n--b--\r\n", "b")

		got, err := io.ReadAll(pr)
		require.NoError(t, err)
		require.Empty(t, got, "a bare first delimiter contributes nothing to the prologue")

		pb, havePB, err := pr.partBegin()
		require.NoError(t, err)
		require.True(t, havePB)
		require.Equal(t, "--b\r\n", string(pb.RawDelimiter))
	})

	t.Run("partBegin without reading", func(t *testing.T) {
		pr := newTestIterator(t, "prologue\r\n--b\r\n\r\nbody\r\n--b--\r\n", "b")

		pb, havePB, err := pr.partBegin()
		require.NoError(t, err)
		require.True(t, havePB, "the delimiter is still returned when Read was skipped")
		require.Equal(t, "\r\n--b\r\n", string(pb.RawDelimiter))
	})

	t.Run("empty frame", func(t *testing.T) {
		pr := newTestIterator(t, "--b--\r\n", "b")

		got, err := io.ReadAll(pr)
		require.NoError(t, err)
		require.Empty(t, got, "a close-delimiter contributes nothing to the prologue")

		pb, havePB, err := pr.partBegin()
		require.NoError(t, err)
		require.True(t, havePB)
		require.True(t, pb.Final)
	})
}

// TestPrologueReaderStopsBeforeTheDelimiter pins that a caller reading with a
// destination smaller than the prologue never receives delimiter or child bytes:
// the delimiter belongs to the child, so the reader must stop where the prologue
// ends.
func TestPrologueReaderStopsBeforeTheDelimiter(t *testing.T) {
	pr := newTestIterator(t,
		"prologue\r\n--b\r\n\r\nBODY-BYTES-SHOULD-NOT-APPEAR\r\n--b--\r\n", "b")

	var got []byte
	buf := make([]byte, 1)
	for {
		n, err := pr.Read(buf)
		got = append(got, buf[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		require.NotZero(t, n, "a read that is neither EOF nor empty makes progress")
	}

	require.Equal(t, "prologue", string(got),
		"the reader must stop at the first delimiter and never copy child bytes")
}
