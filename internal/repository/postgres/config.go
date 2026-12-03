package postgres

import "time"

// Cfg carries the PostgreSQL backend options.
//
// Unlike sqlite.Cfg it has no page-cache, journal or mmap knobs: those are
// properties of an embedded database engine. What is left is the connection
// string, the server's connection budget and the two behaviours the storage
// layer needs from every backend (query logging and automatic migrations).
type Cfg struct {
	// DSN is the PostgreSQL connection string. It duplicates the dsn argument
	// of New and exists so that the maddy_storage root package can alias this
	// struct as PostgresConfig without the caller having to split the
	// connection string out of the options again.
	//
	// New's argument wins: the field is not consulted by this package at all.
	DSN string

	// SlowLogThreshold is the cutoff above which a query is logged at info
	// level instead of debug.
	SlowLogThreshold time.Duration

	// MaxOpenConnections bounds the pool. Zero or negative leaves database/sql's
	// default (unlimited) in place, which is rarely what a deployment wants:
	// PostgreSQL has a server-wide max_connections, and every process with an
	// unbounded pool can exhaust it.
	MaxOpenConnections int

	// MigrateOnOpen applies MigrationsUp as part of New. It is on by default for
	// the command-line tools and off for tests whose schema already exists.
	MigrateOnOpen bool
}
