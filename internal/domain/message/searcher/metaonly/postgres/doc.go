// Package metaonlypostgres is the PostgreSQL implementation of the metaonly
// search strategy.
//
// It mirrors the SQLite sibling (internal/domain/message/searcher/metaonly/sqlite):
// only the statement assembly and the dialect-specific date/flag primitives
// live here, while the condition translation, the order keys and the result-row
// conversion come from metaonlycore and the primitives shared with the rest of
// the PostgreSQL kernels come from internal/repository/postgres/kernel.
//
// The whole date-filter kernel works on the column value's own calendar date:
// the schema stores "timestamp without time zone", so ::date never crosses a
// timezone boundary the way DATE() on a UTC-converted value would.
package metaonlypostgres
