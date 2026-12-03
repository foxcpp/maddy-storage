// Package messagecore holds the parts of the message repository that do not
// name a database dialect: model <-> domain conversion, the denormalised
// envelope columns, the partial-fetch column list and the flag-guard decision.
//
// The two generated model packages, sqlitejetdb/model and postgresjetdb/model,
// are byte-identical by design (design D3): the PostgreSQL binding is generated
// with -skip-model and shares the SQLite model package. Core therefore names
// the SQLite copy; internal/repository/postgres/model_roundtrip_test.go asserts
// the shapes keep matching.
//
// The jet types are named through the SQLite package because go-jet v2.16.1 has
// no dialect-neutral root package: expressions, columns, ColumnList and the
// generated table columns are aliases into one internal type, so a value built
// here is accepted by either dialect. Only the statement assembly in each
// kernel names its own dialect.
//
// Core never constructs a statement and never names a Table or SelectTable:
// those types are nominally per-dialect and stay in the two kernels.
package messagecore
