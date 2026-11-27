package sqlite

import "time"

const (
	// DefaultMMapSizeMB is the memory-mapped I/O window requested from SQLite
	// when Cfg.MMapSizeMB is zero.
	//
	// SQLite clamps this to the SQLITE_MAX_MMAP_SIZE it was compiled with
	// (0x7fff0000, i.e. ~2 GiB, in the builds this project ships), so asking
	// for more is harmless and automatically benefits builds with a larger cap.
	//
	// mmap turns the random page reads of the query planner into page-cache
	// lookups instead of pread(2) calls, and unlike cache_size the mapped
	// region is shared through the OS page cache rather than duplicated per
	// connection. On a 2.8 GiB database holding 200k messages this is worth
	// ~2x on the metadata queries that dominate IMAP latency.
	DefaultMMapSizeMB = 4096

	// DefaultCacheSizeMB is the per-connection page cache size requested when
	// Cfg.CacheSizeMB is zero. Note that this is charged per open connection,
	// so raising it also raises the worst-case memory footprint of the pool.
	DefaultCacheSizeMB = 64

	// DefaultOptimizePeriod is how often the background "PRAGMA optimize" runs
	// when Cfg.OptimizePeriod is zero.
	DefaultOptimizePeriod = 6 * time.Hour

	// DefaultMaxOpenConnections is the default value for MaxOpenConnections. It
	// bounds the private memory used by per-connection page cache: at the default
	// CacheSizeMB, 32 connections cap that at 2 GiB. Without a bound, database/sql
	// allows unlimited connections and the cache size multiplies without limit.
	DefaultMaxOpenConnections = 32

	// optimizeMask is the argument recommended by the SQLite documentation for
	// "PRAGMA optimize" on a freshly opened connection. Bit 0x10000 makes the
	// command examine every table instead of only those already queried by this
	// connection, which matters for us because a pooled connection may be brand
	// new and therefore have no query history to base the decision on.
	//
	// https://www.sqlite.org/lang_analyze.html#periodically_run_pragma_optimize_
	optimizeMask = 0x10002
)

type Cfg struct {
	SlowLogThreshold time.Duration
	MigrateOnOpen    bool

	// DisableOptimizeOnOpen skips the "PRAGMA optimize=0x10002" executed once
	// after the schema is migrated.
	DisableOptimizeOnOpen bool

	// OptimizePeriod is the interval between periodic "PRAGMA optimize" runs.
	// Zero means DefaultOptimizePeriod.
	OptimizePeriod time.Duration

	// NoPeriodicOptimize disables the background "PRAGMA optimize" goroutine.
	// The open-time optimize still runs unless DisableOptimizeOnOpen is set.
	NoPeriodicOptimize bool

	// MMapSizeMB is the memory-mapped I/O window requested from SQLite.
	// Zero means DefaultMMapSizeMB, a negative value disables mmap.
	MMapSizeMB int

	// CacheSizeMB is the per-connection page cache size.
	// Zero means DefaultCacheSizeMB, a negative value leaves SQLite's default
	// (2 MiB) in place.
	CacheSizeMB int

	// MaxOpenConnections specifies the hard limit for open DB handles.
	// This indirectly limits memory growth caused by CacheSizeMB.
	MaxOpenConnections int
}

// mmapBytes resolves Cfg.MMapSizeMB to the byte count passed to SQLite.
// Zero means DefaultMMapSizeMB; a negative value disables mmap.
func (cfg *Cfg) mmapBytes() int64 {
	mb := cfg.MMapSizeMB
	if mb == 0 {
		mb = DefaultMMapSizeMB
	}
	if mb < 0 {
		return 0
	}
	return int64(mb) * 1024 * 1024
}

// cacheSizeKB resolves Cfg.CacheSizeMB to the KiB count passed to SQLite.
// Zero means "do not override SQLite's default".
func (cfg *Cfg) cacheSizeKB() int {
	mb := cfg.CacheSizeMB
	if mb == 0 {
		mb = DefaultCacheSizeMB
	}
	if mb < 0 {
		return 0
	}
	return mb * 1024
}

func (cfg *Cfg) optimizePeriod() time.Duration {
	if cfg.OptimizePeriod <= 0 {
		return DefaultOptimizePeriod
	}
	return cfg.OptimizePeriod
}

func (cfg *Cfg) maxOpenConnections() int {
	if cfg.MaxOpenConnections <= 0 {
		return DefaultMaxOpenConnections
	}
	return cfg.MaxOpenConnections
}
