package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	// Registers the "pgx" database/sql driver name that New opens DSNs with.
	_ "github.com/jackc/pgx/v5/stdlib"
)

// pingTimeout bounds the startup round trip. A refused connection fails
// immediately, but a host that accepts TCP and never answers would otherwise
// hang New for as long as the DSN's own connect_timeout allows (or forever,
// when it is unset).
const pingTimeout = 10 * time.Second

type DB struct {
	cfg *Cfg
	db  *sql.DB

	// Populated for value passed to Tx.
	tx *sql.Tx
}

// New opens a connection pool to dsn. The dsn argument wins over cfg.DSN; see
// Cfg.DSN.
//
// The server is pinged before returning, so an unreachable or misconfigured
// database fails here instead of at the first repository call.
func New(dsn string, cfg Cfg) (DB, error) {
	if dsn == "" {
		return DB{}, fmt.Errorf("postgres: no DSN configured")
	}

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return DB{}, fmt.Errorf("open postgres DSN: %w", err)
	}

	if cfg.MaxOpenConnections > 0 {
		db.SetMaxOpenConns(cfg.MaxOpenConnections)
	}

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return DB{}, fmt.Errorf("connect to postgres: %w", err)
	}

	ret := DB{
		cfg: &cfg,
		db:  db,
	}

	if cfg.MigrateOnOpen {
		if err := ret.MigrationsUp(context.Background()); err != nil {
			_ = db.Close()
			return DB{}, err
		}
	}

	return ret, nil
}

// SQL exposes the underlying pool. It is nil for the Tx-scoped copy handed to
// the Tx callback: statements must go through Exec and Query, which pick the
// transaction up from that copy.
func (db DB) SQL() *sql.DB {
	return db.db
}

func (db DB) Close() error {
	return db.db.Close()
}

func (db DB) IsUniqueConstraintError(err error) bool {
	return IsUniqueConstraintError(err)
}

func (db DB) IsForeignConstraintError(err error) bool {
	return IsForeignConstraintError(err)
}
