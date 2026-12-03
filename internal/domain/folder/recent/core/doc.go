// Package recentcore holds the parts of the recent-UID tracker that do not
// name a database dialect: model <-> domain conversion in both directions.
//
// The two generated model packages, sqlitejetdb/model and postgresjetdb/model,
// are byte-identical by design (design D3): the PostgreSQL binding is generated
// with -skip-model and shares the SQLite model package. Core therefore names
// the SQLite copy; internal/repository/postgres/model_roundtrip_test.go asserts
// the shapes keep matching.
//
// Core never constructs a statement and never names a Table: those types are
// nominally per-dialect and stay in the two kernels. In particular `blob` and
// `where` stay per-dialect even though they are three lines long, because
// `blob` is j.Blob(id[:]) on SQLite and ps.Bytea(id[:]) on PostgreSQL — the
// same divergence as kernel.ULID. That is a deliberate exception to the
// columns-struct pattern, recorded in core-contracts.md §4 so a reviewer does
// not read it as an oversight.
package recentcore
