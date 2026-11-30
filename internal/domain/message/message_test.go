package message

import (
	"testing"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/stretchr/testify/require"
)

func TestNew_GeneratesMissingPartIDs(t *testing.T) {
	msgID := uuid.NewV7()
	keptPartID := uuid.NewV7()

	msg, err := New(&NewMsg{
		ID:      msgID,
		Content: &ContentData{},
		Parts: []NewPart{
			{Path: Path{}, Content: &ContentPartData{ContentSize: 1}, InlineBlob: []byte("a")},
			{ID: keptPartID, Path: Path{1}, Content: &ContentPartData{ContentSize: 2}, InlineBlob: []byte("b")},
			{Path: Path{2}, Content: &ContentPartData{ContentSize: 3}, InlineBlob: []byte("c")},
		},
	}, metadata.New())
	require.NoError(t, err)

	require.Equal(t, msgID, msg.ID, "message ID must not be replaced when a part has no ID")
	require.Equal(t, keptPartID, msg.Parts[1].ID)
	require.NotEqual(t, uuid.UUID{}, msg.Parts[0].ID)
	require.NotEqual(t, uuid.UUID{}, msg.Parts[2].ID)
	require.NotEqual(t, msg.Parts[0].ID, msg.Parts[2].ID)
}

// TestCopy_CarriesDedupFacts pins the one path that duplicates parts: a copy of a
// part whose blob was published by this write must still know it published it,
// otherwise releasing the copy would look like releasing a blob it only adopted.
func TestCopy_CarriesDedupFacts(t *testing.T) {
	m := &Msg{
		Parts: []Part{{
			ID:             uuid.NewV7(),
			Path:           Path{1},
			Content:        &ContentPartData{ContentSize: 1},
			ExternalBlobID: "dedup/abc",
			Deduped:        true,
			Created:        true,
		}},
	}

	copied := m.Copy(1)

	require.NotEqual(t, m.Parts[0].ID, copied.Parts[0].ID)
	require.Equal(t, "dedup/abc", copied.Parts[0].ExternalBlobID)
	require.True(t, copied.Parts[0].Deduped)
	require.True(t, copied.Parts[0].Created)
}
