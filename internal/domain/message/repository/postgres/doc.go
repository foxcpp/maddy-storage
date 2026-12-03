// Package messagepostgres is the PostgreSQL implementation of message.Repo.
//
// It mirrors the SQLite sibling (internal/domain/message/repository/sqlite)
// statement for statement: only the statement assembly and the dialect-specific
// bits live here, while model <-> domain conversion, the denormalised envelope
// columns, the partial-fetch column list and the flag-guard decision come from
// messagecore, and the primitives shared with the rest of the PostgreSQL
// kernels come from internal/repository/postgres/kernel.
//
// The flag fan-out in fanOutFlagChange deliberately duplicates
// folderpostgres.BumpHighestModSeq: a repository package must not import
// another repository package. Both call their dialect's Greatest, so the two
// statements stay identical by construction.
package messagepostgres
