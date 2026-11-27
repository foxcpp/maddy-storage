package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
)

type DB struct {
	cfg *Cfg
	db  *sql.DB

	// Populated for value passed to Tx.
	tx *sql.Tx

	// opt is non-nil only for the value returned by New/NewMemory, never for
	// the Tx-scoped copy. Close uses it to stop the background optimizer.
	opt *periodicOptimize
}

type ImplementationType string

const (
	ImplementationNone    ImplementationType = ""        // no default implementation
	ImplementationCGo     ImplementationType = "cgo"     // github.com/mattn/go-sqlite3 (default for CGo builds)
	ImplementationModernc ImplementationType = "modernc" // modernc.org/sqlite (default for non-CGo builds)
	ImplementationTurso   ImplementationType = "turso"   // turso.tech/database/tursogo (experimental, non-functional now)
)

func DefaultImplementation() ImplementationType {
	return impl
}

func New(path string, cfg Cfg) (DB, error) {
	db, err := open(path, &cfg)
	if err != nil {
		return DB{}, err
	}

	ret := DB{
		cfg: &cfg,
		db:  db,
	}

	if cfg.MigrateOnOpen {
		if err := ret.MigrationsUp(context.Background()); err != nil {
			return DB{}, err
		}
	}

	if n := cfg.maxOpenConnections(); n > 0 {
		db.SetMaxOpenConns(n)
	}

	if err := ret.optimizeOnOpen(context.Background()); err != nil {
		return DB{}, err
	}

	ret.startPeriodicOptimize()

	return ret, nil
}

func NewMemory(cfg Cfg) (DB, error) {
	db, err := open(":memory:", &cfg)
	if err != nil {
		return DB{}, err
	}

	db.SetMaxIdleConns(1)
	db.SetMaxOpenConns(1)

	ret := DB{cfg: &cfg, db: db}

	if err := ret.MigrationsUp(context.Background()); err != nil {
		return DB{}, err
	}

	if err := ret.optimizeOnOpen(context.Background()); err != nil {
		return DB{}, err
	}

	ret.startPeriodicOptimize()

	return ret, nil
}

// optimizeOnOpen runs "PRAGMA optimize" once so the planner has statistics
// from the very first query. Without statistics it keeps choosing the wide
// messages table over the covering indexes.
func (db DB) optimizeOnOpen(ctx context.Context) error {
	if db.cfg.DisableOptimizeOnOpen {
		return nil
	}
	return db.optimize(ctx)
}

func (db DB) optimize(ctx context.Context) error {
	contextlib.Logger(ctx).Debug("running PRAGMA optimize")

	if _, err := db.db.ExecContext(ctx, fmt.Sprintf("PRAGMA optimize=%#x", optimizeMask)); err != nil {
		return fmt.Errorf("PRAGMA optimize: %w", err)
	}
	return nil
}

// startPeriodicOptimize launches the goroutine that periodically refreshes
// query planner statistics. It is stopped by Close.
func (db DB) startPeriodicOptimize() {
	if db.cfg.NoPeriodicOptimize {
		return
	}

	db.opt = startPeriodicOptimize(db.cfg.optimizePeriod(), func(ctx context.Context) error {
		return db.optimize(ctx)
	})
}

func (db DB) SQL() *sql.DB {
	return db.db
}

func (db DB) Close() error {
	if db.opt != nil {
		db.opt.stop()
	}

	return db.db.Close()
}

func (db DB) IsUniqueConstraintError(err error) bool {
	return IsUniqueConstraintError(err)
}

func (db DB) IsForeignConstraintError(err error) bool {
	return IsForeignConstraintError(err)
}
