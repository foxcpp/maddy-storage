//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	// Registers the "pgx" driver for the raw administrative connections below.
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// Test database provisioning.
//
// This package must not depend on github.com/foxcpp/maddy-storage, so it cannot
// use internal/pkg/repos/test's template fixture; the logic below is a trimmed
// copy of it. There is no template database either: these tests apply the
// migrations themselves through New(MigrateOnOpen: true), which is exactly what
// migrations.go needs exercised. A per-test database keeps the tests isolated
// without the template plumbing.
//
// One server per test binary (a container, unless -test.pg-dsn points at an
// existing one), started lazily behind a sync.Once because there is no TestMain
// and testcontainers cannot start from init().

var (
	flagPgDSN = flag.String("test.pg-dsn", "", "PostgreSQL DSN to use instead of starting a container")

	pgServerOnce sync.Once
	pgAdminDSN   string
	pgServerErr  error

	pgDatabaseCounter atomic.Uint64
)

const (
	// pgIdentifierMaxLen is PostgreSQL's NAMEDATALEN-1: longer identifiers are
	// silently truncated by the server, which would collapse our uniqueness
	// suffix.
	pgIdentifierMaxLen = 63
	pgDatabasePrefix   = "maddy_test_"
)

// pgAdmin returns the DSN of the administrative database for the test binary.
func pgAdmin(t *testing.T) string {
	t.Helper()

	pgServerOnce.Do(func() {
		pgAdminDSN, pgServerErr = pgStartServer()
	})
	if pgServerErr != nil {
		t.Fatalf("postgres server: %v", pgServerErr)
	}

	return pgAdminDSN
}

func pgStartServer() (string, error) {
	if *flagPgDSN != "" {
		return *flagPgDSN, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	ctr, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("postgres"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		return "", fmt.Errorf("start container: %w", err)
	}
	// No explicit teardown: the container has to outlive every test in the
	// binary, and testcontainers' reaper removes it when the process exits.

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", fmt.Errorf("container connection string: %w", err)
	}

	return dsn, nil
}

// pgTestDSN creates a throwaway database and returns its DSN. The database is
// dropped when the test finishes.
func pgTestDSN(t *testing.T) string {
	t.Helper()

	adminDSN := pgAdmin(t)
	name := pgDatabaseName(t.Name())

	require.NoError(t, pgExecAdmin(adminDSN, fmt.Sprintf(`CREATE DATABASE %s`,
		pgQuoteIdent(name))), "create test database %q", name)

	t.Cleanup(func() {
		// FORCE is required: the test's own pool may still be open, and a plain
		// DROP refuses to run while any session is attached.
		require.NoError(t, pgExecAdmin(adminDSN, fmt.Sprintf(`DROP DATABASE %s WITH (FORCE)`,
			pgQuoteIdent(name))), "drop test database %q", name)
	})

	return pgDSNWithDatabase(adminDSN, name)
}

// newTestDB mints a fresh database with the full schema applied and a pool
// bound to it.
func newTestDB(t *testing.T) postgres.DB {
	t.Helper()

	return openTestDB(t, postgres.Cfg{MigrateOnOpen: true})
}

// openTestDB mints a fresh, empty database and opens it with cfg.
func openTestDB(t *testing.T, cfg postgres.Cfg) postgres.DB {
	t.Helper()

	dsn := pgTestDSN(t)

	db, err := postgres.New(dsn, cfg)
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	return db
}

// pgExecAdmin runs a single statement on a short-lived administrative
// connection. Creating and dropping databases cannot happen inside a
// transaction block, so each statement gets its own Exec.
func pgExecAdmin(adminDSN, stmt string) error {
	db, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(context.Background(), stmt)
	return err
}

// pgDatabaseName derives a per-test database name. The test name alone is not
// unique (subtests sharing a long prefix truncate to the same identifier) and
// not safe as written (unquoted identifiers fold to lowercase, so TestFoo and
// testfoo would collide). The PID is part of the name because -test.pg-dsn may
// point several package binaries at one server, each with its own counter.
func pgDatabaseName(testName string) string {
	suffix := "_" + strconv.Itoa(os.Getpid()) + "_" + strconv.FormatUint(pgDatabaseCounter.Add(1), 10)

	body := pgSanitizeIdent(testName, pgIdentifierMaxLen-len(pgDatabasePrefix)-len(suffix))
	if body == "" {
		body = "test"
	}

	return pgDatabasePrefix + body + suffix
}

// pgSanitizeIdent lowercases s and replaces everything outside [a-z0-9_] so the
// result is a safe unquoted identifier body, truncated to at most max bytes.
func pgSanitizeIdent(s string, max int) string {
	if max < 1 {
		max = 1
	}

	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}

	out := b.String()
	if len(out) > max {
		out = out[:max]
	}

	return out
}

func pgQuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// pgDSNWithDatabase points dsn at another database, preserving whatever other
// parameters (host, port, credentials, sslmode, ...) it carries.
func pgDSNWithDatabase(dsn, dbName string) string {
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		u.Path = "/" + dbName
		return u.String()
	}

	// Keyword/value form: a repeated key overrides the earlier one.
	return dsn + " dbname=" + dbName
}
