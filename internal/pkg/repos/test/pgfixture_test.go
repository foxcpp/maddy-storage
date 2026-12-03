//go:build postgres

package testrepos

import (
	"database/sql"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEachTestGetsItsOwnDatabase(t *testing.T) {
	a := pgTemplateDSN(t)
	b := pgTemplateDSN(t)
	require.NotEqual(t, a, b, "each call must mint a distinct database")

	dbA, err := sql.Open("pgx", a)
	require.NoError(t, err)
	defer dbA.Close()

	_, err = dbA.Exec(`CREATE TABLE IF NOT EXISTS probe(v text)`)
	require.NoError(t, err)
	_, err = dbA.Exec(`INSERT INTO probe VALUES ('a')`)
	require.NoError(t, err)

	dbB, err := sql.Open("pgx", b)
	require.NoError(t, err)
	defer dbB.Close()

	// b starts from the template, so the schema is there but a's row is not.
	// The table has to be created in b as well: the clone is of the template,
	// not of a, which is the whole point of the fixture.
	_, err = dbB.Exec(`CREATE TABLE IF NOT EXISTS probe(v text)`)
	require.NoError(t, err)

	var n int
	require.NoError(t, dbB.QueryRow(`SELECT count(*) FROM probe`).Scan(&n))
	require.Equal(t, 0, n, "b must not see a's row")
}

func TestTemplateSchemaIsPresentInEveryClone(t *testing.T) {
	for _, dsn := range []string{pgTemplateDSN(t), pgTemplateDSN(t)} {
		db, err := sql.Open("pgx", dsn)
		require.NoError(t, err)
		defer db.Close()

		var n int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM accounts`).Scan(&n))
		require.Equal(t, 0, n)
	}
}

// pgTemplateName calls pgFixture so the template name is populated, then
// returns it. Internal to the test file: the package has no reason to widen its
// API for its own tests.
func pgTemplateName(t *testing.T) string {
	t.Helper()

	pgFixture(t)
	return pgTemplateDB
}

func TestNoDatabaseLeaksAcrossCycles(t *testing.T) {
	if testing.Short() {
		t.Skip("100 clone cycles")
	}

	admin, err := sql.Open("pgx", pgFixture(t))
	require.NoError(t, err)
	defer admin.Close()

	// Cleanups for the clones registered here run when this subtest returns.
	t.Run("cycles", func(t *testing.T) {
		for i := 0; i < 100; i++ {
			db, err := sql.Open("pgx", pgTemplateDSN(t))
			require.NoError(t, err)
			require.NoError(t, db.Close())
		}
	})

	// Only this process's databases are counted: one CI service container
	// hosts every package binary at once, so a server-wide count is a
	// cross-process total that would fail a correct run. pgFreshDatabaseName
	// and pgFreshTemplateName both embed "_<pid>_"; strpos is used rather than
	// LIKE because "_" is a single-character wildcard in LIKE. The template is
	// excluded explicitly: its name carries the same pid segment.
	var n int
	suffix := "_" + strconv.Itoa(os.Getpid()) + "_"
	require.NoError(t, admin.QueryRow(
		`SELECT count(*) FROM pg_database
		 WHERE datname LIKE 'maddy_test_%' AND strpos(datname, $1) > 0 AND datname <> $2`,
		suffix, pgTemplateName(t),
	).Scan(&n))
	// The bound is deliberately tight: a leak of all 100 clones is exactly what
	// this test exists to catch.
	require.LessOrEqual(t, n, 5, "cleanup must keep outstanding databases bounded")
}

func TestLongSharedPrefixNamesDoNotCollide(t *testing.T) {
	prefix := "TestLongSharedPrefixNamesDoNotCollide_with_a_really_long_shared_prefix_that_exceeds_the_identifier_budget_"

	var a, b string
	t.Run(prefix+"a", func(t *testing.T) { a = pgTemplateDSN(t) })
	t.Run(prefix+"b", func(t *testing.T) { b = pgTemplateDSN(t) })
	require.NotEqual(t, a, b)

	// The sanitising path has the same truncation budget, so names that differ
	// only past it in characters that all fold to `_` must stay distinct too.
	var c, d string
	t.Run(prefix+"c-++", func(t *testing.T) { c = pgTemplateDSN(t) })
	t.Run(prefix+"c--", func(t *testing.T) { d = pgTemplateDSN(t) })
	require.NotEqual(t, c, d)
}

func TestIsolationDoesNotAssumeEmptySchema(t *testing.T) {
	// Future work may need in-DB fixtures: tests are allowed to assume the
	// schema is present and current, but never that the tables are empty.
	seed := func(db *sql.DB) error {
		_, err := db.Exec(
			`INSERT INTO accounts (id, name) VALUES (decode('0102030405060708090a0b0c0d0e0f10', 'hex'), 'seeded@example.invalid')`,
		)
		return err
	}

	// Two independent clones of a seeded template; each seeded template is
	// unmarked and dropped when the test finishes.
	dsnA := pgTemplateWithFixtures(t, seed)
	dsnB := pgTemplateWithFixtures(t, seed)

	dbA, err := sql.Open("pgx", dsnA)
	require.NoError(t, err)
	defer dbA.Close()

	dbB, err := sql.Open("pgx", dsnB)
	require.NoError(t, err)
	defer dbB.Close()

	for _, db := range []*sql.DB{dbA, dbB} {
		var n int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM accounts WHERE name = 'seeded@example.invalid'`).Scan(&n))
		require.Equal(t, 1, n, "the clone must carry the template's seeded row")
	}

	// A write in the first clone stays invisible to the second.
	_, err = dbA.Exec(
		`INSERT INTO accounts (id, name) VALUES (decode('1112131415161718191a1b1c1d1e1f20', 'hex'), 'written@example.invalid')`,
	)
	require.NoError(t, err)

	var n int
	require.NoError(t, dbB.QueryRow(`SELECT count(*) FROM accounts WHERE name = 'written@example.invalid'`).Scan(&n))
	require.Equal(t, 0, n, "clones must not share writes")
}
