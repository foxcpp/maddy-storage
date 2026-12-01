//go:build cgo && !no_sqlite && !turso && !modernc

package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/mattn/go-sqlite3"
	_ "github.com/mattn/go-sqlite3"
)

const impl = ImplementationCGo

// cgoDriver is a private driver instance rather than the globally registered
// "sqlite3" one, so that nothing here changes the behaviour of unrelated users
// of mattn/go-sqlite3 in the same process, and re-opening databases with
// different Cfg values cannot conflict.
var cgoDriver = &sqlite3.SQLiteDriver{}

func open(dsn string, cfg *Cfg) (*sql.DB, error) {
	return sql.OpenDB(cgoConnector{
		dsn:         addParams(dsn, cfg),
		mmapBytes:   cfg.mmapBytes(),
		cacheSizeKB: cfg.cacheSizeKB(),
	}), nil
}

// cgoConnector adapts SQLiteDriver to database/sql without global registration.
type cgoConnector struct {
	dsn         string
	mmapBytes   int64
	cacheSizeKB int
}

func (c cgoConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := cgoDriver.Open(c.dsn)
	if err != nil {
		return nil, err
	}

	conn, ok := raw.(*sqlite3.SQLiteConn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("unexpected connection type %T", raw)
	}

	if err := c.applyPragmas(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}

	return conn, nil
}

// applyPragmas sets the per-connection tuning that mattn/go-sqlite3 has no DSN
// parameter for. DSN handling in that driver only knows a fixed list of keys,
// so mmap_size and cache_size have to be issued as statements.
func (c cgoConnector) applyPragmas(conn *sqlite3.SQLiteConn) error {
	exec := func(name, value string) error {
		if _, err := conn.Exec(fmt.Sprintf("PRAGMA %s=%s", name, value), nil); err != nil {
			return fmt.Errorf("PRAGMA %s=%s: %w", name, value, err)
		}
		return nil
	}

	// mmap_size takes bytes. 0 disables it, leaving pread(2) for every page read.
	if c.mmapBytes > 0 {
		if err := exec("mmap_size", fmt.Sprint(c.mmapBytes)); err != nil {
			return err
		}
	}

	// cache_size takes a page count, or a negative number meaning KiB.
	if c.cacheSizeKB > 0 {
		if err := exec("cache_size", fmt.Sprintf("-%d", c.cacheSizeKB)); err != nil {
			return err
		}
	}

	return nil
}

func (c cgoConnector) Driver() driver.Driver {
	return cgoDriver
}

func addParams(dsn string, cfg *Cfg) string {
	if !strings.HasPrefix(dsn, "file:") {
		dsn = "file:" + dsn
	}
	if !strings.Contains(dsn, "?") {
		dsn += "?"
	} else {
		dsn += "&"
	}

	dsn += "_fk=ON&_auto_vacuum=FULL&_journal_mode=WAL&_sync=NORMAL&_busy_timeout=10000"

	return dsn
}

func IsUniqueConstraintError(err error) bool {
	var sqlErr sqlite3.Error
	if errors.As(err, &sqlErr) && errors.Is(sqlErr.ExtendedCode, sqlite3.ErrConstraintUnique) {
		return true
	}
	return false
}

func IsForeignConstraintError(err error) bool {
	var sqlErr sqlite3.Error
	if errors.As(err, &sqlErr) {
		if errors.Is(sqlErr.ExtendedCode, sqlite3.ErrConstraintForeignKey) {
			return true
		}
		if errors.Is(sqlErr.ExtendedCode, sqlite3.ErrConstraintTrigger) && strings.Contains(sqlErr.Error(), "FOREIGN KEY") {
			return true
		}
		return false
	}
	return false
}
