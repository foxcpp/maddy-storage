package message

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

// TestContentPartDataEpilogueJSONRoundTrip covers the wire form of the
// multipart epilogue: it survives the DTO codec and stays absent when unset.
func TestContentPartDataEpilogueJSONRoundTrip(t *testing.T) {
	in := &ContentPartData{Type: "multipart/mixed", Epilogue: []byte("bye\r\n")}
	raw, err := json.Marshal(in)
	require.NoError(t, err)

	var out ContentPartData
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, in.Epilogue, out.Epilogue)

	// An absent epilogue must not appear in the encoding.
	bare, err := json.Marshal(&ContentPartData{Type: "text/plain"})
	require.NoError(t, err)
	require.NotContains(t, string(bare), "epilogue")
}
