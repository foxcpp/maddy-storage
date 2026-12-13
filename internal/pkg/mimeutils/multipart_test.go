package mimeutils

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMultipartWriterCloseWith pins that CloseWith closes the last part like
// Close and then writes the supplied delimiter verbatim, so a frame whose close
// delimiter lost its leading line break to an enclosing frame is reproduced.
func TestMultipartWriterCloseWith(t *testing.T) {
	write := func(closeWith []byte) string {
		var out bytes.Buffer
		w := NewMultipartWriter(&out, "b")
		if _, err := w.CreatePart(); err != nil {
			t.Fatal(err)
		}
		if closeWith == nil {
			require.NoError(t, w.Close())
		} else {
			require.NoError(t, w.CloseWith(closeWith))
		}
		return out.String()
	}

	require.Equal(t, "--b\r\n\r\n--b--\r\n", write(nil),
		"an empty close delimiter must fall back to Close")
	require.Equal(t, "--b\r\n\r\n--b--\r\n", write([]byte("\r\n--b--\r\n")))
	require.Equal(t, "--b\r\n\r\n--b--\r\n", write([]byte{}),
		"an empty slice follows the same fallback as nil")

	// The bare close is the shape Close cannot produce: no leading line break.
	require.Equal(t, "--b\r\n--b--\r\n", write([]byte("--b--\r\n")),
		"the bare close drops the line break Close would insert")
	require.Equal(t, "--b\r\n--b--   \r\n", write([]byte("--b--   \r\n")),
		"transport padding is replayed too")
	require.Equal(t, "--b\r\n--b--", write([]byte("--b--")),
		"a close delimiter without a trailing line break is written as recorded")
}
