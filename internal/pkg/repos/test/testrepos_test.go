package testrepos

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewDispatchesOnFlag(t *testing.T) {
	*flagDB = "sqlite"
	db, rc := New(t)
	require.NotNil(t, db)
	require.NotNil(t, rc.Account())
}

func TestPostgresArmReturnsContainer(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a PostgreSQL container")
	}

	*flagDB = "postgres"
	defer func() { *flagDB = "sqlite" }()

	db, rc := New(t)
	require.NotNil(t, db)
	require.NotNil(t, rc) // getters are filled by later tasks
}
