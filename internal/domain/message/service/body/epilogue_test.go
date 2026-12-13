package body

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/testutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// epilogueMultipartRaw builds a multipart/mixed with one text child and an
// epilogue of epilogueLen 'e' octets after the close delimiter.
func epilogueMultipartRaw(epilogueLen int) string {
	return "Content-Type: multipart/mixed; boundary=o\r\n\r\n" +
		"--o\r\nContent-Type: text/plain\r\n\r\nbody\r\n--o--\r\n" +
		strings.Repeat("e", epilogueLen)
}

// stageAndRenderDefault is stageAndRender for a caller that needs its own
// context, so the staging logs reach an observer.
func stageAndRenderDefault(t *testing.T, stager *Stager, blobs *storememory.Store, ctx context.Context,
	raw string,
) (*PreparedMessage, *message.Msg, uint32, bytes.Buffer) {
	t.Helper()

	prepared, err := stager.rawMessage(ctx, uuid.NewV7(), time.Time{}, nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })

	stored, err := message.New(prepared.Message, nil)
	require.NoError(t, err)

	renderer := NewRenderer(blobs, stager.codec)
	opts := WriteOptions{Specifier: PartDefault}
	size, err := renderer.PartSize(ctx, stored, message.EmptyPath(), opts)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, renderer.WritePart(ctx, stored, message.EmptyPath(), &out, opts))

	return prepared, stored, size, out
}

// TestStagerMultipartEpilogueCap pins the bound on kept epilogue bytes: octets
// past MaxEpilogueSize are discarded with a warning, and TotalSize still
// describes exactly the octets a render emits. The render is the input
// truncated at the cap, so RFC822.SIZE stays consistent with BODY[].
func TestStagerMultipartEpilogueCap(t *testing.T) {
	cases := []struct {
		name        string
		epilogueLen int
		wantKept    int
		wantDiscard int
	}{
		{name: "over the cap", epilogueLen: 2000, wantKept: 1024, wantDiscard: 976},
		{name: "at the cap", epilogueLen: 1024, wantKept: 1024, wantDiscard: 0},
		{name: "one byte over the cap", epilogueLen: 1025, wantKept: 1024, wantDiscard: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			ctx := contextlib.WithLogger(context.Background(), zap.New(core))

			stager, blobs, _ := newTestStager(t, Config{MaxEpilogueSize: 1024}, compress.Config{}, nil)

			raw := epilogueMultipartRaw(tc.epilogueLen)

			prepared, stored, size, out := stageAndRenderDefault(t, stager, blobs, ctx, raw)

			root := partAtPath(t, prepared.Message, message.EmptyPath())

			require.Len(t, root.Content.Epilogue, tc.wantKept,
				"the kept epilogue is bounded by MaxEpilogueSize")
			require.Equal(t, strings.Repeat("e", tc.wantKept), string(root.Content.Epilogue),
				"the kept octets are a prefix of the input epilogue")
			require.Equal(t, tc.wantDiscard, len(raw)-int(stored.TotalSize),
				"the octets the cap discarded are exactly what TotalSize no longer covers")
			require.Equal(t, uint32(out.Len()), size, "PartSize must equal the rendered length")
			require.Equal(t, raw[:len(raw)-tc.wantDiscard], out.String(),
				"the render is the input truncated at the cap, with nothing beyond it")

			truncated := logs.FilterMessage("multipart epilogue truncated").All()
			if tc.wantDiscard == 0 {
				require.Empty(t, truncated, "an epilogue within the cap is kept whole without a warning")
				return
			}

			require.Len(t, truncated, 1, "a truncated epilogue is warned about")
			require.Equal(t, int64(tc.wantKept), truncated[0].ContextMap()["kept"])
			require.Equal(t, int64(1024), truncated[0].ContextMap()["limit"])
		})
	}
}

// TestStagerMultipartWithoutFraming pins that a multipart with neither prologue
// nor epilogue keeps the framing sizes it had before multipart framing was
// recorded verbatim: the parts still partition the input and PartSize still
// equals the rendered length.
func TestStagerMultipartWithoutFraming(t *testing.T) {
	stager, blobs, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := strings.ReplaceAll(testutils.MessageMultipart, "\n", "\r\n")

	prepared, stored, size, out := stageAndRender(t, stager, blobs, raw)

	root := partAtPath(t, prepared.Message, message.EmptyPath())
	child := partAtPath(t, prepared.Message, message.Path{1})

	require.Equal(t, uint32(217), stored.TotalSize, "the fixture is the 217-byte multipart")
	require.Equal(t, uint32(136), root.Content.HeaderSize)
	require.Equal(t, int64(6), root.Content.HeaderLines)
	require.Equal(t, uint32(26), root.Content.MultipartSize,
		"the open and close delimiters, with no prologue and no epilogue")
	require.Equal(t, int64(3), root.Content.MultipartLines)
	require.Empty(t, root.Content.Epilogue)

	require.Equal(t, uint32(48), child.Content.HeaderSize)
	require.Equal(t, uint32(7), child.Content.ContentSize)
	require.Equal(t, int64(1), child.Content.ContentLines)
	require.Zero(t, child.Content.MultipartLines)

	require.Equal(t, uint32(out.Len()), size, "PartSize must equal the rendered length")
	require.Equal(t, raw, out.String(), "a message without framing must round-trip untouched")
}
