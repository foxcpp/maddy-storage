package testrepos

import (
	"flag"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	sqliterepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

var (
	flagSqliteFile = flag.Bool("test.sqlite-file", false, "When SQLite is used, use file instead of in-memory DB")
)

func Sqlite(t *testing.T) (sqlite.DB, repos.Container) {
	t.Helper()

	t.Log("sqlite3 driver:", sqlite.DefaultImplementation())

	var (
		db  sqlite.DB
		err error
	)
	if *flagSqliteFile {
		dir := t.TempDir()
		t.Log("temporary directory:", dir)
		db, err = sqlite.New(filepath.Join(dir, "test.db"), sqlite.Cfg{
			SlowLogThreshold: 10 * time.Millisecond,
			MigrateOnOpen:    true,
		})
	} else {
		db, err = sqlite.NewMemory(sqlite.Cfg{
			SlowLogThreshold: 10 * time.Millisecond,
			MigrateOnOpen:    true,
		})
	}
	if err != nil {
		t.Fatal(err)
	}

	return db, sqliterepos.New(sqliterepos.ReposConfig{}, db)
}
