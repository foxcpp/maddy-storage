package foldersqlite_test

// This benchmark measures Watcher.Sync against a database containing many
// folders, so the cost of the ROW_NUMBER() seqnum windows is visible. Run it
// against a copy of a real database:
//
//	BENCH_SQLITE_FILE=/path/to/copy.db go test \
//	    ./internal/domain/folder/repository/sqlite \
//	    -run XXX -bench BenchmarkWatcher_Sync -benchtime 20x
//
// Sync is a pure read, so the same file can be reused across runs.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	foldersqlite "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/oklog/ulid/v2"
)

// BenchmarkWatcher_Sync polls both the smallest and the largest folder. The
// small folder guards the case the fix targeted: while the seqnum windows were
// unscoped, the cost of a poll was independent of the polled folder's size and
// proportional to the number of entries in the whole database, so polling a
// small folder was as expensive as polling the biggest one. The large folder
// guards against trading that away for a regression on big folders.
func BenchmarkWatcher_Sync(b *testing.B) {
	path := os.Getenv("BENCH_SQLITE_FILE")
	if path == "" {
		b.Skip("set BENCH_SQLITE_FILE to a database copy to run this benchmark")
	}

	ctx := context.Background()
	db, err := sqlite.New(path, sqlite.Cfg{
		SlowLogThreshold: time.Hour,
		MigrateOnOpen:    false,
	})
	if err != nil {
		b.Fatalf("open %s: %v", path, err)
	}
	b.Cleanup(func() { _ = db.Close() })

	w := foldersqlite.NewWatcher(foldersqlite.WatcherConfig{
		PollInterval:   time.Second,
		MaxSyncEntries: 10000,
	}, db)

	small, smallN := edgeFolders(b, db, false)
	large, largeN := edgeFolders(b, db, true)

	b.Run("small", func(b *testing.B) {
		b.Logf("folder %v with %d entries", small, smallN)
		runBench(b, db, w, small)
	})
	b.Run("large", func(b *testing.B) {
		b.Logf("folder %v with %d entries", large, largeN)
		runBench(b, db, w, large)
	})

	_ = ctx
}

// runBench polls folderID repeatedly. The snapshot is placed just behind the
// current state so the query returns the most recent appends and flag updates,
// which is what a client that has been idle for a moment sees.
func runBench(b *testing.B, db sqlite.DB, w *foldersqlite.Watcher, folderID ulid.ULID) {
	b.Helper()
	ctx := context.Background()

	var state struct {
		ModSeq  int64 `alias:"state.modseq"`
		Created int64 `alias:"state.created"`
		Deleted int64 `alias:"state.deleted"`
	}
	stmt := j.SELECT(
		j.COALESCE(j.MAX(table.Messages.Modseq), j.Int(0)).AS("state.modseq"),
		j.COALESCE(j.MAX(table.FolderEntries.CreatedAtModseq), j.Int(0)).AS("state.created"),
		j.COALESCE(
			sqlite.FILTER(j.MAX(table.FolderEntries.DeletedAtModseq)).
				WHERE(table.FolderEntries.DeletedAtModseq.IS_NOT_NULL()),
			j.Int(0),
		).AS("state.deleted"),
	).
		FROM(table.FolderEntries.
			INNER_JOIN(table.Messages, table.Messages.ID.EQ(table.FolderEntries.MessageID))).
		WHERE(table.FolderEntries.FolderID.EQ(sqlite.ULID(folderID)))
	if err := db.Query(ctx, stmt, &state); err != nil {
		b.Fatalf("current modseq: %v", err)
	}

	seen := folder.ModSeqState{
		CreatesAt: folder.ModSeq(max(state.Created-100, 0)),
		UpdatesAt: folder.ModSeq(max(state.ModSeq-100, 0)),
		DeletesAt: folder.ModSeq(state.Deleted),
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		changes, err := w.Sync(ctx, []ulid.ULID{folderID}, seen, folder.ChangeAllMessage)
		if err != nil {
			b.Fatalf("sync: %v", err)
		}
		if len(changes) == 0 {
			b.Fatal("sync returned no changes, benchmark state is not exercising the query")
		}
	}
}

// edgeFolders returns the smallest (largest=false) or largest folder by entry
// count, together with that count.
func edgeFolders(b *testing.B, db sqlite.DB, largest bool) (ulid.ULID, int64) {
	b.Helper()

	order := j.COUNT(j.STAR).ASC()
	if largest {
		order = j.COUNT(j.STAR).DESC()
	}

	var rows []struct {
		FolderID []byte `alias:"folder.id"`
		Entries  int64  `alias:"folder.entries"`
	}
	stmt := j.SELECT(
		table.FolderEntries.FolderID.AS("folder.id"),
		j.COUNT(j.STAR).AS("folder.entries"),
	).
		FROM(table.FolderEntries).
		GROUP_BY(table.FolderEntries.FolderID).
		ORDER_BY(order).
		LIMIT(1)
	if err := db.Query(context.Background(), stmt, &rows); err != nil {
		b.Fatalf("list folders: %v", err)
	}
	if len(rows) == 0 {
		b.Fatal("database has no folders")
	}

	var id ulid.ULID
	copy(id[:], rows[0].FolderID)

	return id, rows[0].Entries
}
