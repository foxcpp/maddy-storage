package testrepos

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// PostgreSQL test fixture.
//
// One server (a testcontainers-go container, unless -test.pg-dsn points at an
// existing one) and one schema-carrying template database are created per test
// binary, lazily and behind a sync.Once: there is no TestMain in this
// repository to hang that lifecycle off, and testcontainers cannot start from
// init(). Every pgTemplateDSN call then clones the template into a database of
// its own, so tests may run in parallel and mutate freely.

var (
	flagPgDSN = flag.String("test.pg-dsn", os.Getenv("TEST_PG_DSN"), "PostgreSQL DSN to use instead of starting a container")

	pgFixtureOnce sync.Once
	pgAdminDSN    string
	pgTemplateDB  string
	pgFixtureErr  error

	pgDatabaseCounter atomic.Uint64
)

const (
	// pgIdentifierMaxLen is PostgreSQL's NAMEDATALEN-1: longer identifiers are
	// silently truncated by the server, which would collapse our uniqueness
	// suffix. Keep everything we generate within this budget.
	pgIdentifierMaxLen = 63
	pgDatabasePrefix   = "maddy_test_"
)

// pgFixture returns the DSN of the administrative database for the whole test
// binary, starting the server and building the template on first use.
func pgFixture(t *testing.T) string {
	t.Helper()

	pgFixtureOnce.Do(func() {
		pgAdminDSN, pgTemplateDB, pgFixtureErr = pgStartFixture()
	})
	if pgFixtureErr != nil {
		t.Fatalf("postgres fixture: %v", pgFixtureErr)
	}

	return pgAdminDSN
}

// pgTemplateDSN returns the DSN of a fresh database cloned from the migrated
// template. The database is dropped when the test finishes.
func pgTemplateDSN(t *testing.T) string {
	t.Helper()

	return pgCloneTemplate(t, pgFixture(t), pgTemplateDB)
}

// pgTemplateWithFixtures is pgTemplateDSN for tests that need rows to already
// be present when the clone is created. Seed runs against the template
// database after the schema is applied and before the pool used to build it is
// closed, so the rows are copied into every clone.
//
// The seeded template is destroyed again when t finishes: it is unmarked and
// dropped in a cleanup registered *before* the clone's, so the clone goes first
// (cleanups run last-in-first-out) and a shared -test.pg-dsn server does not
// accumulate one template per call.
func pgTemplateWithFixtures(t *testing.T, seed func(*sql.DB) error) string {
	t.Helper()

	adminDSN := pgFixture(t)
	templateDB := pgFreshTemplateName()

	if err := pgBuildTemplate(adminDSN, templateDB, seed); err != nil {
		_ = pgDestroyTemplate(adminDSN, templateDB)
		t.Fatalf("postgres fixture: build seeded template database %q: %v", templateDB, err)
	}

	t.Cleanup(func() {
		if err := pgDestroyTemplate(adminDSN, templateDB); err != nil {
			t.Errorf("postgres fixture: clean up seeded template database %q: %v", templateDB, err)
		}
	})

	return pgCloneTemplate(t, adminDSN, templateDB)
}

// pgDestroyTemplate lifts the template restrictions and drops the database. A
// template cannot be dropped while it is marked as one, and ALLOW_CONNECTIONS =
// false has to be cleared first: PostgreSQL refuses to clear IS_TEMPLATE on a
// database that still forbids connections.
func pgDestroyTemplate(adminDSN, name string) error {
	for _, stmt := range []string{
		fmt.Sprintf(`ALTER DATABASE %s ALLOW_CONNECTIONS = true`, pgQuoteIdent(name)),
		fmt.Sprintf(`ALTER DATABASE %s IS_TEMPLATE = false`, pgQuoteIdent(name)),
		fmt.Sprintf(`DROP DATABASE %s WITH (FORCE)`, pgQuoteIdent(name)),
	} {
		if err := pgExecAdmin(adminDSN, stmt); err != nil {
			return err
		}
	}

	return nil
}

// pgCloneTemplate creates a database cloned from templateDB and returns its
// DSN. The clone is dropped when t finishes.
func pgCloneTemplate(t *testing.T, adminDSN, templateDB string) string {
	t.Helper()

	name := pgFreshDatabaseName(t.Name())

	if err := pgExecAdmin(adminDSN, fmt.Sprintf(`CREATE DATABASE %s TEMPLATE %s`,
		pgQuoteIdent(name), pgQuoteIdent(templateDB))); err != nil {
		t.Fatalf("postgres fixture: create database %q: %v", name, err)
	}

	t.Cleanup(func() {
		// FORCE is required: the test's own pool may still be open, and a plain
		// DROP refuses to run while any session is attached.
		if err := pgExecAdmin(adminDSN, fmt.Sprintf(`DROP DATABASE %s WITH (FORCE)`, pgQuoteIdent(name))); err != nil {
			t.Errorf("postgres fixture: drop database %q: %v", name, err)
		}
	})

	return pgDSNWithDatabase(adminDSN, name)
}

func pgStartFixture() (adminDSN, templateDB string, err error) {
	adminDSN = *flagPgDSN
	if adminDSN == "" {
		adminDSN, err = pgStartContainer()
		if err != nil {
			return "", "", err
		}
	}

	templateDB = pgFreshTemplateName()
	if err := pgBuildTemplate(adminDSN, templateDB, nil); err != nil {
		return "", "", fmt.Errorf("build template database %q: %w", templateDB, err)
	}

	return adminDSN, templateDB, nil
}

func pgStartContainer() (string, error) {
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
	// The container has no explicit teardown: it must outlive every test in the
	// binary, and testcontainers' reaper removes it when the process exits.

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", fmt.Errorf("container connection string: %w", err)
	}

	return dsn, nil
}

// pgBuildTemplate creates templateDB, applies the schema into it, runs seed (if
// non-nil) against it, then freezes it as a template. The database must be
// fully populated before the ALTER statements: a template is cloned as-is, and
// marking it stops all further use.
func pgBuildTemplate(adminDSN, templateDB string, seed func(*sql.DB) error) error {
	ctx := context.Background()

	migSQL, err := pgMigrationUpSQL()
	if err != nil {
		return err
	}

	if err := pgExecAdmin(adminDSN, fmt.Sprintf(`CREATE DATABASE %s`, pgQuoteIdent(templateDB))); err != nil {
		return err
	}

	tmpl, err := sql.Open("pgx", pgDSNWithDatabase(adminDSN, templateDB))
	if err != nil {
		return err
	}
	// Zero bind arguments keep pgx on the simple query protocol, which is what
	// lets the whole migration -- dollar-quoted function bodies included -- go
	// through as a single Exec.
	_, migrateErr := tmpl.ExecContext(ctx, migSQL)
	if migrateErr == nil && seed != nil {
		// Seed before the pool is closed: ALLOW_CONNECTIONS = false below
		// rejects new sessions, so the database has to be fully populated
		// first, and the seeding session must be gone by then.
		if err := seed(tmpl); err != nil {
			_ = tmpl.Close()
			return fmt.Errorf("seed template database: %w", err)
		}
	}
	closeErr := tmpl.Close()
	if migrateErr != nil {
		return fmt.Errorf("apply %s: %w", pgMigrationPath(), migrateErr)
	}
	if closeErr != nil {
		return closeErr
	}

	// Both statements are required. IS_TEMPLATE alone still accepts
	// connections, and one stray session makes every clone fail with
	// `source database ... is being accessed by other users`.
	for _, stmt := range []string{
		fmt.Sprintf(`ALTER DATABASE %s IS_TEMPLATE = true`, pgQuoteIdent(templateDB)),
		fmt.Sprintf(`ALTER DATABASE %s ALLOW_CONNECTIONS = false`, pgQuoteIdent(templateDB)),
	} {
		if err := pgExecAdmin(adminDSN, stmt); err != nil {
			return err
		}
	}

	return nil
}

// pgExecAdmin runs a single statement on a short-lived administrative
// connection. Creating and dropping databases cannot happen inside a
// transaction block, so each statement gets its own Exec.
func pgExecAdmin(adminDSN, stmt string) error {
	db, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.ExecContext(context.Background(), stmt)
	return err
}

func pgMigrationPath() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "internal/repository/postgres/migrations/00001_init.sql"
	}

	return filepath.Join(filepath.Dir(file), "../../../repository/postgres/migrations/00001_init.sql")
}

// pgMigrationUpSQL reads the Up half of the init migration. The file carries
// both halves with goose annotations, so feeding it to a plain Exec verbatim
// would apply the schema and immediately tear it down again.
func pgMigrationUpSQL() (string, error) {
	path := pgMigrationPath()

	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read migration: %w", err)
	}

	const downMarker = "-- +goose Down"
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == downMarker {
			return strings.Join(lines[:i], "\n"), nil
		}
	}

	return "", fmt.Errorf("read migration %s: no %q marker", path, downMarker)
}

// pgFreshDatabaseName derives a per-test database name from the test name. The
// test name is not enough on its own: it is neither unique (subtests sharing a
// long prefix truncate to the same identifier) nor safe as written (unquoted
// identifiers fold to lowercase, so TestFoo and testfoo would collide).
//
// The PID is part of the name because -test.pg-dsn may point several package
// binaries at one server, and each binary has its own counter: without it, two
// long test names truncating alike in different packages would collide.
func pgFreshDatabaseName(testName string) string {
	suffix := "_" + strconv.Itoa(os.Getpid()) + "_" + strconv.FormatUint(pgDatabaseCounter.Add(1), 10)

	body := pgSanitizeIdent(testName, pgIdentifierMaxLen-len(pgDatabasePrefix)-len(suffix))
	if body == "" {
		body = "test"
	}

	return pgDatabasePrefix + body + suffix
}

func pgFreshTemplateName() string {
	// A pid+nanotime suffix keeps concurrently running test binaries that share
	// one server through -test.pg-dsn off each other's template.
	return "maddy_test_template_" + strconv.Itoa(os.Getpid()) + "_" + strconv.FormatInt(time.Now().UnixNano(), 16)
}

// pgSanitizeIdent lowercases s and replaces everything outside [a-z0-9_] so the
// result is a safe unquoted identifier body, truncated to at most max bytes.
// The output is pure ASCII, so byte and character counts agree.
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
