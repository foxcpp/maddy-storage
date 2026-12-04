// Package metaonlycore holds the parts of the metaonly searcher that do not
// name a database dialect: the condition-to-predicate translation, the flag
// subqueries, the order keys and the result-row conversion.
//
// The two generated model packages, sqlitejetdb/model and postgresjetdb/model,
// are byte-identical by design: the PostgreSQL binding is generated
// with -skip-model and shares the SQLite model package. Core therefore names
// the SQLite copy, and the generated table columns it reads are aliased into
// internal/jet identically by both dialect packages, so either dialect's table
// package can fill Columns.
//
// The jet types are named through the SQLite package because go-jet v2.16.1 has
// no dialect-neutral root package: expressions, columns and OrderByClause are
// aliases into one internal type, so a value built here is accepted by either
// dialect. Only the statement assembly in each repository names its own dialect.
//
// Core never constructs a statement and never names a Table or SelectTable:
// those types are nominally per-dialect and stay in the two repositories. What does
// differ between the dialects — calendar-date comparison, instant comparison,
// the sent-date fallback and the scalar max — is named through DBHelpers.
package metaonlycore
