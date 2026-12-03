//go:build postgres

package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	ps "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// accountsTable is a hand-built binding for the migrated accounts table. It
// uses the same jet builders the repositories do, so the transaction tests
// exercise the real statement path rather than raw SQL.
var (
	accountsTable = ps.NewTable("public", "accounts", "", accountsID, accountsName)
	accountsID    = ps.ByteaColumn("id")
	accountsName  = ps.StringColumn("name")
)

func insertAccount(id byte, name string) ps.Statement {
	return accountsTable.INSERT(accountsID, accountsName).
		VALUES(ps.Bytea([]byte{id}), ps.String(name))
}

func TestIsolationLevels(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	for _, tc := range []struct {
		lvl  sql.IsolationLevel
		want string
	}{
		{sql.LevelReadCommitted, "read committed"},
		{sql.LevelRepeatableRead, "repeatable read"},
		{sql.LevelSerializable, "serializable"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			var dest struct{ X string }

			err := db.TxIsolation(ctx, false, tc.lvl, func(tx sqlcommon.Tx) error {
				return tx.Query(ctx,
					ps.SELECT(ps.Func("current_setting", ps.String("transaction_isolation")).AS("x")),
					&dest)
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, dest.X)
		})
	}
}

func TestReadOnlyRefusesWrites(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	err := db.TxIsolation(ctx, true, sql.LevelReadCommitted, func(tx sqlcommon.Tx) error {
		_, err := tx.Exec(ctx, insertAccount(1, "read-only"))
		return err
	})

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "25006", pgErr.Code, "read-only transaction must reject the write")
}

func TestTxCommitsAndRollsBack(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	insert := insertAccount(1, "tx")

	errRollback := errors.New("rollback")
	err := db.Tx(ctx, false, func(tx sqlcommon.Tx) error {
		_, err := tx.Exec(ctx, insert)
		require.NoError(t, err)
		require.Equal(t, 1, countAccounts(t, ctx, tx), "tx must observe its own writes")
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)
	require.Equal(t, 0, countAccounts(t, ctx, db), "rolled back insert must not be visible")

	require.NoError(t, db.Tx(ctx, false, func(tx sqlcommon.Tx) error {
		_, err := tx.Exec(ctx, insert)
		return err
	}))
	require.Equal(t, 1, countAccounts(t, ctx, db), "committed insert must be visible")
}

func countAccounts(t *testing.T, ctx context.Context, db sqlcommon.Tx) int {
	t.Helper()

	var dest struct{ Count int64 }
	stmt := ps.SELECT(ps.COUNT(ps.STAR).AS("count")).FROM(accountsTable)
	require.NoError(t, db.Query(ctx, stmt, &dest))

	return int(dest.Count)
}
