package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
)

// The exported helpers only step one version, so the backfill is observed through
// the provider directly: it has to start from the state 00001 leaves behind, a
// zero counter row that already exists when 00002 runs.
func TestMigration_BackfillsPendingSinceForZeroRows(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// NewMemory migrates on open, so a file database without MigrateOnOpen is the
	// only way to start from an empty schema and stop at 00001.
	db, err := New(filepath.Join(t.TempDir(), "mig.db"), Cfg{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	p, err := db.createGooseProvider(ctx)
	require.NoError(t, err)

	// Migrate to 00001 only, mimicking a database from before this change.
	_, err = p.UpTo(ctx, 1)
	require.NoError(t, err)

	// A row that reached zero before the tombstone column existed.
	_, err = db.Exec(ctx, table.MessagesExternalIDCounters.INSERT(
		table.MessagesExternalIDCounters.ExternalID,
		table.MessagesExternalIDCounters.Copies,
	).VALUES("legacy-zero", 0))
	require.NoError(t, err)
	// A referenced row must not be stamped by the backfill: its grace period has
	// not started, so a stamp would make it look reclaimable the moment copies
	// reaches zero.
	_, err = db.Exec(ctx, table.MessagesExternalIDCounters.INSERT(
		table.MessagesExternalIDCounters.ExternalID,
		table.MessagesExternalIDCounters.Copies,
	).VALUES("legacy-live", 2))
	require.NoError(t, err)

	_, err = p.UpTo(ctx, 2)
	require.NoError(t, err)

	var rows []model.MessagesExternalIDCounters
	require.NoError(t, db.Query(ctx, j.SELECT(
		table.MessagesExternalIDCounters.ExternalID,
		table.MessagesExternalIDCounters.PendingSince,
	).FROM(table.MessagesExternalIDCounters), &rows))
	require.Len(t, rows, 2)

	stamp := make(map[string]*int64, len(rows))
	for _, r := range rows {
		stamp[r.ExternalID] = r.PendingSince
	}

	require.NotNil(t, stamp["legacy-zero"], "a pre-existing zero row must be backfilled")
	require.Nil(t, stamp["legacy-live"], "a referenced row must not be stamped")
}
