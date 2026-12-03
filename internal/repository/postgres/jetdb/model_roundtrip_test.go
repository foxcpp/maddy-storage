package jetdb

import (
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/stretchr/testify/require"
)

// A compile-time assertion that the shared model matches the PostgreSQL column
// types: a nullable envelope column and a non-nullable one, plus a []byte id.
func TestModelShape(t *testing.T) {
	m := model.Messages{
		ID:              []byte{1},
		Date:            time.Now(),
		ReceivedAt:      time.Now(),
		TotalSize:       1,
		Modseq:          1,
		CreatedAtModseq: 1,
		CreatedAt:       1,
		UpdatedAt:       1,
		Meta:            []byte("{}"),
		Content:         []byte("{}"),
		EnvelopeDate:    new(time.Time),
		FromAddr:        new(string),
	}
	require.Len(t, m.ID, 1)
	require.NotNil(t, m.EnvelopeDate)
}
