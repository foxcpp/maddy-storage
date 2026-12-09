package body

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/testutils"
	"github.com/stretchr/testify/require"
)

func TestStagerPrependPartInlineNoContent(t *testing.T) {
	stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	msg := &message.NewMsg{
		ID: uuid.NewV7(),
		Parts: []message.NewPart{{
			ID:         uuid.NewV7(),
			Path:       message.EmptyPath(),
			Content:    nil,
			InlineBlob: []byte("body"),
		}},
	}

	err := stager.PrependPartInline(context.Background(), msg, message.EmptyPath(), []byte("x"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "no content data")
	require.Nil(t, msg.Parts[0].Content, "the part must be left untouched")
	require.Equal(t, []byte("body"), msg.Parts[0].InlineBlob)
}

func TestStagerPrependPartInlineMissingPath(t *testing.T) {
	stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)

	raw := strings.ReplaceAll(testutils.MessageMultipart, "\n", "\r\n")
	prepared, err := stager.PrepareMessage(context.Background(), uuid.NewV7(), time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })

	err = stager.PrependPartInline(context.Background(), prepared.Message, message.Path{9, 9}, []byte("x"))
	require.Error(t, err, "a missing path is a programming error and must not be ignored")
	require.Contains(t, err.Error(), "9.9")
}
