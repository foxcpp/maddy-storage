//go:build postgres

package postgres_test

import (
	"context"
	"testing"

	ps "github.com/go-jet/jet/v2/postgres"
	"github.com/stretchr/testify/require"
)

// rawSQL wraps a statement jet cannot build (DDL) in a raw jet statement so it
// still goes through DB.Exec and the code under test.
func rawSQL(query string) ps.Statement {
	return ps.RawStatement(query)
}

func TestConstraintClassification(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()

	parent := ps.NewTable("public", "p", "", ps.ByteaColumn("id"))
	childID := ps.ByteaColumn("id")
	childParentID := ps.ByteaColumn("parent_id")
	child := ps.NewTable("public", "t", "", childID, childParentID)

	_, err := db.Exec(ctx, rawSQL(`CREATE TABLE p (id bytea PRIMARY KEY)`))
	require.NoError(t, err)
	_, err = db.Exec(ctx, rawSQL(`CREATE TABLE t (id bytea PRIMARY KEY, parent_id bytea REFERENCES p(id))`))
	require.NoError(t, err)

	insertChild := func(id, parentID []byte) ps.Statement {
		return child.INSERT(childID, childParentID).VALUES(ps.Bytea(id), ps.Bytea(parentID))
	}

	_, err = db.Exec(ctx, parent.INSERT(ps.ByteaColumn("id")).VALUES(ps.Bytea([]byte{10})))
	require.NoError(t, err)
	_, err = db.Exec(ctx, insertChild([]byte{1}, []byte{10}))
	require.NoError(t, err)

	// Duplicate primary key.
	_, err = db.Exec(ctx, insertChild([]byte{1}, []byte{10}))
	require.Error(t, err)
	require.True(t, db.IsUniqueConstraintError(err), "duplicate PK must classify as unique: %v", err)
	require.False(t, db.IsForeignConstraintError(err))

	// Absent parent.
	_, err = db.Exec(ctx, insertChild([]byte{2}, []byte{99}))
	require.Error(t, err)
	require.True(t, db.IsForeignConstraintError(err), "missing parent must classify as foreign key: %v", err)
	require.False(t, db.IsUniqueConstraintError(err))

	// Malformed statement.
	_, err = db.Exec(ctx, rawSQL(`SELECT * FROM no_such_table`))
	require.Error(t, err)
	require.False(t, db.IsUniqueConstraintError(err))
	require.False(t, db.IsForeignConstraintError(err))
}
