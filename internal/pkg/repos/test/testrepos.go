package testrepos

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	repospostgres "github.com/foxcpp/maddy-storage/internal/pkg/repos/postgres"
	sqliterepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/sqlite"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos/test/pgfixture"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
)

// defaultOrEnv returns the value of the environment variable key, or fallback
// when it is unset. The backend is selected by -test.db, but CI cannot pass a
// flag to a package whose test binary does not link this package: every such
// binary rejects the unknown flag before running any test, so `go test ./...`
// would abort. An environment default lets plain `go test ./...` work.
func defaultOrEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

var (
	flagDB         = flag.String("test.db", defaultOrEnv("TEST_DB", "sqlite"), "Database/repository implementation to use")
	flagSqliteFile = flag.Bool("test.sqlite-file", false, "When SQLite is used, use file instead of in-memory DB")
)

// New returns a database and repository container for the backend selected
// with -test.db, so a test suite can be pointed at another implementation
// without changing its code.
func New(t *testing.T) (sqlcommon.DB, repos.Container) {
	t.Helper()

	t.Logf("Using database %s", *flagDB)

	switch *flagDB {
	case "sqlite":
		return Sqlite(t)
	case "postgres":
		return Postgres(t)
	default:
		t.Fatalf("unknown -test.db %q", *flagDB)
		return nil, nil
	}
}

// DBImplementation reports the backend selected with -test.db.
//
// It is the only way another package can read the flag without redeclaring it:
// a second flag.String("test.db", ...) in a package that shares a test binary
// panics on duplicate flag registration.
func DBImplementation() string { return *flagDB }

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

// Postgres returns a container scoped to a fresh database cloned from the
// migrated template. The template already carries the schema, so migrations
// stay off: re-running them would be a no-op at best and a version mismatch at
// worst.
func Postgres(t *testing.T) (postgres.DB, repos.Container) {
	t.Helper()

	pdb, err := postgres.New(pgfixture.ForTest(t), postgres.Cfg{
		SlowLogThreshold: 10 * time.Millisecond,
		MigrateOnOpen:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pdb.Close() })

	return pdb, repospostgres.New(repospostgres.ReposConfig{}, pdb)
}
