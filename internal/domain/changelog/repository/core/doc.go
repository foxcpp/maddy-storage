// Package changelogcore holds the parts of the changelog repository that do
// not name a database dialect: model <-> domain conversion.
//
// The two generated model packages, sqlitejetdb/model and postgresjetdb/model,
// are byte-identical by design (design D3): the PostgreSQL binding is generated
// with -skip-model and shares the SQLite model package. Core therefore names
// the SQLite copy; internal/repository/postgres/model_roundtrip_test.go asserts
// the shapes keep matching.
//
// The helpers below are plain Go: they convert between []byte and uuid.UUID
// and have no dialect in them, so they live here rather than in the SQLite
// repository package. Importing that package from core would pull a dialect in
// for no reason.
package changelogcore
