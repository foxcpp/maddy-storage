//go:build postgres

package postgres_test

import (
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/stretchr/testify/require"
)

func TestConfig(t *testing.T) {
	t.Run("unreachable server fails fast", func(t *testing.T) {
		start := time.Now()

		_, err := postgres.New("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable", postgres.Cfg{})
		require.Error(t, err)
		require.Less(t, time.Since(start), 10*time.Second, "ping must not hang")
	})

	t.Run("missing DSN is rejected", func(t *testing.T) {
		_, err := postgres.New("", postgres.Cfg{DSN: "postgres://ignored/db"})
		require.ErrorContains(t, err, "no DSN configured")
	})

	t.Run("max open connections is honoured", func(t *testing.T) {
		db := openTestDB(t, postgres.Cfg{MaxOpenConnections: 3})

		require.Equal(t, 3, db.SQL().Stats().MaxOpenConnections)
	})
}
