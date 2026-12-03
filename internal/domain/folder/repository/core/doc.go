// Package foldercore holds the parts of the folder repository that do not name
// a database dialect: filter/predicate construction, ordering keys, the
// modseq-visibility predicate, sequence-number scoping, range conditions and
// model <-> domain conversion.
//
// The two generated model packages, sqlitejetdb/model and postgresjetdb/model,
// are byte-identical by design (design D3): the PostgreSQL binding is generated
// with -skip-model and shares the SQLite model package. Core therefore names
// the SQLite copy; internal/repository/postgres/model_roundtrip_test.go asserts
// the shapes keep matching.
//
// The jet types are named through the SQLite package because go-jet v2.16.1 has
// no dialect-neutral root package: expressions, columns and OrderByClause are
// aliases into one internal type, so a value built here is accepted by either
// dialect. Only the statement assembly in each kernel names its own dialect.
//
// Core never constructs a statement and never names a Table or SelectTable:
// those types are nominally per-dialect and stay in the two kernels.
package foldercore
