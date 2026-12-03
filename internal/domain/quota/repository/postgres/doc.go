// Package quotapostgres is the PostgreSQL implementation of quota.Repo.
//
// It mirrors the SQLite sibling (internal/domain/quota/repository/sqlite): only
// the statement assembly and the dialect-specific bits live here, while
// model <-> domain conversion comes from quotacore and the primitives shared
// with the rest of the PostgreSQL kernels come from
// internal/repository/postgres/kernel.
//
// Unlike every other ported repository, this one adds behaviour: TryAddUsage and
// RemoveUsage lock the account's usage row before reading it, because PostgreSQL
// runs at READ COMMITTED and the SQLite twin's plain read-then-write would lose
// an increment (design D9). See the comments on those two methods.
package quotapostgres
