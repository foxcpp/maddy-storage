// Package pgfixture provides the PostgreSQL test fixture.
//
// One server (a testcontainers-go container, unless -test.pg-dsn points at an
// existing one) and one schema-carrying template database are created per test
// binary, lazily and behind a sync.Once: there is no TestMain in this
// repository to hang that lifecycle off, and testcontainers cannot start from
// init(). Every ForTest call then clones the template into a database of
// its own, so tests may run in parallel and mutate freely.
package pgfixture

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
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

var (
	flagPgDSN = flag.String("test.postgres-dsn", os.Getenv("TEST_PG_DSN"), "PostgreSQL DSN to use instead of starting a container")

	fixtureStart        sync.Once
	preparedTemplateDSN string
	preparedTemplateDB  string
	prepareErr          error

	pgDatabaseCounter atomic.Uint64
)

const (
	// identifierMaxLen is PostgreSQL's NAMEDATALEN-1: longer identifiers are
	// silently truncated by the server, which would collapse our uniqueness
	// suffix. Keep everything we generate within this budget.
	identifierMaxLen = 63
	dbPrefix         = "maddy_test_"
)

// ForTest returns the DSN of a fresh database cloned from the migrated
// template. The database is dropped when the test finishes.
func ForTest(t *testing.T) (dsn string) {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping PostgreSQL-tests in short mode")
	}

	return cloneTemplate(t, prepareTemplateDB(t), preparedTemplateDB)
}

// prepareTemplateDB returns the DSN of the administrative database for the whole test
// binary, starting the server and building the template on first use.
func prepareTemplateDB(t *testing.T) (dsn string) {
	t.Helper()

	fixtureStart.Do(func() {
		preparedTemplateDSN, preparedTemplateDB, prepareErr = prepareTestDBServer()
	})
	if prepareErr != nil {
		t.Fatalf("postgres fixture: %v", prepareErr)
	}

	return preparedTemplateDSN
}

// templateWithFixtures is fixture for tests that need rows to already
// be present when the clone is created. Seed runs against the template
// database after the schema is applied and before the pool used to build it is
// closed, so the rows are copied into every clone.
//
// The seeded template is destroyed again when t finishes: it is unmarked and
// dropped in a cleanup registered *before* the clone's, so the clone goes first
// (cleanups run last-in-first-out) and a shared -test.pg-dsn server does not
// accumulate one template per call.
func templateWithFixtures(t *testing.T, seed func(*sql.DB) error) string {
	t.Helper()

	adminDSN := prepareTemplateDB(t)
	templateDB := generateTemplateName()

	if err := buildTemplateDB(adminDSN, templateDB, seed); err != nil {
		_ = dropTemplate(adminDSN, templateDB)
		t.Fatalf("postgres fixture: build seeded template database %q: %v", templateDB, err)
	}

	t.Cleanup(func() {
		if err := dropTemplate(adminDSN, templateDB); err != nil {
			t.Errorf("postgres fixture: clean up seeded template database %q: %v", templateDB, err)
		}
	})

	return cloneTemplate(t, adminDSN, templateDB)
}

// dropTemplate lifts the template restrictions and drops the database. A
// template cannot be dropped while it is marked as one, and ALLOW_CONNECTIONS =
// false has to be cleared first: PostgreSQL refuses to clear IS_TEMPLATE on a
// database that still forbids connections.
func dropTemplate(adminDSN, name string) error {
	for _, stmt := range []string{
		fmt.Sprintf(`ALTER DATABASE %s ALLOW_CONNECTIONS = true`, quoteIdent(name)),
		fmt.Sprintf(`ALTER DATABASE %s IS_TEMPLATE = false`, quoteIdent(name)),
		fmt.Sprintf(`DROP DATABASE %s WITH (FORCE)`, quoteIdent(name)),
	} {
		if err := execAdmin(adminDSN, stmt); err != nil {
			return err
		}
	}

	return nil
}

// cloneTemplate creates a database cloned from preparedTemplateDB and returns its
// DSN. The clone is dropped when t finishes.
func cloneTemplate(t *testing.T, adminDSN, templateDB string) string {
	t.Helper()

	name := dbNameForTest(t.Name())

	if err := execAdmin(adminDSN, fmt.Sprintf(`CREATE DATABASE %s TEMPLATE %s`,
		quoteIdent(name), quoteIdent(templateDB))); err != nil {
		t.Fatalf("postgres fixture: create database %q: %v", name, err)
	}

	t.Cleanup(func() {
		// FORCE is required: the test's own pool may still be open, and a plain
		// DROP refuses to run while any session is attached.
		if err := execAdmin(adminDSN, fmt.Sprintf(`DROP DATABASE %s WITH (FORCE)`, quoteIdent(name))); err != nil {
			t.Errorf("postgres fixture: drop database %q: %v", name, err)
		}
	})

	return replaceDSNDatabase(adminDSN, name)
}

func prepareTestDBServer() (templateDSN, templateDB string, err error) {
	templateDSN = *flagPgDSN
	if templateDSN == "" {
		templateDSN, err = startContainer()
		if err != nil {
			return "", "", err
		}
	}

	templateDB = generateTemplateName()
	if err := buildTemplateDB(templateDSN, templateDB, nil); err != nil {
		return "", "", fmt.Errorf("build template database %q: %w", templateDB, err)
	}

	return templateDSN, templateDB, nil
}

func startContainer() (string, error) {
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

// buildTemplateDB creates preparedTemplateDB, applies the schema into it, runs seed (if
// non-nil) against it, then freezes it as a template. The database must be
// fully populated before the ALTER statements: a template is cloned as-is, and
// marking it stops all further use.
func buildTemplateDB(adminDSN, templateDB string, seed func(*sql.DB) error) error {
	ctx := context.Background()

	if err := execAdmin(adminDSN, fmt.Sprintf(`CREATE DATABASE %s`, quoteIdent(templateDB))); err != nil {
		return err
	}

	repo, err := postgres.New(replaceDSNDatabase(adminDSN, templateDB), postgres.Cfg{
		MaxOpenConnections: 1,
	})
	if err != nil {
		return err
	}

	if err := repo.MigrationsUp(ctx); err != nil {
		_ = repo.Close()
		return err
	}

	if seed != nil {
		if err := seed(repo.SQL()); err != nil {
			_ = repo.Close()
			return err
		}
	}

	if err := repo.Close(); err != nil {
		return err
	}

	// Both statements are required. IS_TEMPLATE alone still accepts
	// connections, and one stray session makes every clone fail with
	// `source database ... is being accessed by other users`.
	for _, stmt := range []string{
		fmt.Sprintf(`ALTER DATABASE %s IS_TEMPLATE = true`, quoteIdent(templateDB)),
		fmt.Sprintf(`ALTER DATABASE %s ALLOW_CONNECTIONS = false`, quoteIdent(templateDB)),
	} {
		if err := execAdmin(adminDSN, stmt); err != nil {
			return err
		}
	}

	return nil
}

// execAdmin runs a single statement on a short-lived administrative
// connection. Creating and dropping databases cannot happen inside a
// transaction block, so each statement gets its own Exec.
func execAdmin(adminDSN, stmt string) error {
	db, err := pgx.Connect(context.TODO(), adminDSN)
	if err != nil {
		return err
	}
	defer db.Close(context.TODO())

	_, err = db.Exec(context.TODO(), stmt)
	return err
}

// dbNameForTest derives a per-test database name from the test name. The
// test name is not enough on its own: it is neither unique (subtests sharing a
// long prefix truncate to the same identifier) nor safe as written (unquoted
// identifiers fold to lowercase, so TestFoo and testfoo would collide).
//
// The PID is part of the name because -test.pg-dsn may point several package
// binaries at one server, and each binary has its own counter: without it, two
// long test names truncating alike in different packages would collide.
func dbNameForTest(testName string) string {
	suffix := "_" + strconv.Itoa(os.Getpid()) + "_" + strconv.FormatUint(pgDatabaseCounter.Add(1), 10)

	body := sanitizeIdent(testName, identifierMaxLen-len(dbPrefix)-len(suffix))
	if body == "" {
		body = "test"
	}

	return dbPrefix + body + suffix
}

func generateTemplateName() string {
	// A pid+nanotime suffix keeps concurrently running test binaries that share
	// one server through -test.pg-dsn off each other's template.
	return "maddy_test_template_" + strconv.Itoa(os.Getpid()) + "_" + strconv.FormatInt(time.Now().UnixNano(), 16)
}

// sanitizeIdent lowercases s and replaces everything outside [a-z0-9_] so the
// result is a safe unquoted identifier body, truncated to at most max bytes.
// The output is pure ASCII, so byte and character counts agree.
func sanitizeIdent(s string, max int) string {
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

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// replaceDSNDatabase points dsn at another database, preserving whatever other
// parameters (host, port, credentials, sslmode, ...) it carries.
func replaceDSNDatabase(dsn, dbName string) string {
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		u.Path = "/" + dbName
		return u.String()
	}

	// Keyword/value form: a repeated key overrides the earlier one.
	return dsn + " dbname=" + dbName
}
