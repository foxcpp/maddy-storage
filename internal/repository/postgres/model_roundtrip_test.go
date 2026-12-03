package postgres_test

import (
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/stretchr/testify/require"
)

// A compile-time assertion that the shared model matches the PostgreSQL column
// types: a nullable envelope column and a non-nullable one, plus a []byte id.
//
// The PostgreSQL binding is generated with -skip-model and shares the sqlite
// model package, which only works while every column keeps a type that maps to
// the same Go type in both dialects: bytea rather than uuid, bigint rather than
// boolean, timestamp without time zone rather than timestamptz.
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
