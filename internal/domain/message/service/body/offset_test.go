package body

import (
	"bytes"
	"io"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOffsetWriter_Write(t *testing.T) {
	for range 1000 {
		offset := rand.Int31n(8192)
		size := rand.Int31n(8192)
		trailer := rand.Int31n(8192)

		stream := strings.Repeat("A", int(offset)) +
			strings.Repeat("B", int(size)) +
			strings.Repeat("C", int(trailer))

		var output bytes.Buffer
		w := offsetWriter{
			W:      &output,
			Offset: int64(offset),
			Size:   int64(size),
		}
		// Hide strings.Reader.WriteTo so io.CopyBuffer actually splits the
		// stream into multiple Write calls, as the renderer does.
		reader := readerOnly{strings.NewReader(stream)}
		// io.CopyBuffer panics on an empty buffer, so the size must be >= 1.
		if _, err := io.CopyBuffer(&w, reader, make([]byte, 1+int(rand.Int31n(8192)))); err != nil {
			t.Fatal(err)
		}

		// Size=0 is an open-ended range: it starts at offset and runs to the
		// end of the stream.
		expected := stream[int(offset):]
		if size > 0 {
			expected = expected[:size]
		}
		require.Equal(t, expected, output.String())
	}
}

type readerOnly struct {
	io.Reader
}
