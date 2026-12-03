// Package folderpostgres is the PostgreSQL implementation of folder.Repo and
// folder.IMAPRepo.
//
// It mirrors the SQLite sibling (internal/domain/folder/repository/sqlite):
// only the statement assembly and the dialect-specific bits live here, while
// filtering, ordering, modseq visibility, sequence-number scoping, range
// conditions and model <-> domain conversion come from foldercore and the
// primitives shared with the rest of the PostgreSQL kernels come from
// internal/repository/postgres/kernel.
package folderpostgres
