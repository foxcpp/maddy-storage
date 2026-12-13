package message

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/require"
)

// TestContentPartDataEpilogueJSONRoundTrip covers the wire form of the
// multipart epilogue: it is stored under the epilogue key and stays absent
// when unset.
func TestContentPartDataEpilogueJSONRoundTrip(t *testing.T) {
	in := &ContentPartData{Type: "multipart/mixed", Epilogue: []byte("bye\r\n")}
	raw, err := json.Marshal(in)
	require.NoError(t, err)
	require.Contains(t, string(raw), "\"epilogue\":")

	var out ContentPartData
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, in.Epilogue, out.Epilogue)

	// An absent epilogue must not appear in the encoding.
	bare, err := json.Marshal(&ContentPartData{Type: "text/html"})
	require.NoError(t, err)
	require.NotContains(t, string(bare), "epilogue")
}

// TestContentPartDataWithoutEpilogueDecodes covers rows written before the
// epilogue field existed: the missing key must decode to a nil slice.
func TestContentPartDataWithoutEpilogueDecodes(t *testing.T) {
	var out ContentPartData
	require.NoError(t, json.Unmarshal([]byte(`{"type":"multipart/mixed"}`), &out))
	require.Nil(t, out.Epilogue)
}
