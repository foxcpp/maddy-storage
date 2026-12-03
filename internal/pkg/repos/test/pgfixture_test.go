//go:build postgres

package testrepos

import (
	"database/sql"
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
