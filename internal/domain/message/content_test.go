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

// TestContentPartDataCloseDelimiterJSONRoundTrip covers the wire form of the
// replayed close delimiter: it is stored under the close_delimiter key and stays
// absent when the frame never reached a close delimiter.
func TestContentPartDataCloseDelimiterJSONRoundTrip(t *testing.T) {
	in := &ContentPartData{Type: "multipart/mixed", CloseDelimiter: []byte("--o--\r\n")}
	raw, err := json.Marshal(in)
	require.NoError(t, err)
	require.Contains(t, string(raw), "\"close_delimiter\":")

	var out ContentPartData
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, in.CloseDelimiter, out.CloseDelimiter)

	bare, err := json.Marshal(&ContentPartData{Type: "text/html"})
	require.NoError(t, err)
	require.NotContains(t, string(bare), "close_delimiter")
}

// TestContentPartDataOpenDelimiterJSONRoundTrip covers the wire form of the
// delimiter that introduces a part: it is stored under the open_delimiter key and
// stays absent when the part has none.
func TestContentPartDataOpenDelimiterJSONRoundTrip(t *testing.T) {
	in := &ContentPartData{IsMIMEPart: true, OpenDelimiter: []byte("\r\n--o\r\n")}
	raw, err := json.Marshal(in)
	require.NoError(t, err)
	require.Contains(t, string(raw), "\"open_delimiter\":")

	var out ContentPartData
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, in.OpenDelimiter, out.OpenDelimiter)

	bare, err := json.Marshal(&ContentPartData{})
	require.NoError(t, err)
	require.NotContains(t, string(bare), "open_delimiter")
}

// TestContentPartDataTrailingDelimiterJSONRoundTrip covers the wire form of a
// delimiter the input ended on with no child after it: it is stored under the
// trailing_delimiter key and stays absent otherwise.
func TestContentPartDataTrailingDelimiterJSONRoundTrip(t *testing.T) {
	in := &ContentPartData{TrailingDelimiter: []byte("\r\n--o\r\n")}
	raw, err := json.Marshal(in)
	require.NoError(t, err)
	require.Contains(t, string(raw), "\"trailing_delimiter\":")

	var out ContentPartData
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, in.TrailingDelimiter, out.TrailingDelimiter)

	bare, err := json.Marshal(&ContentPartData{})
	require.NoError(t, err)
	require.NotContains(t, string(bare), "trailing_delimiter")
}
