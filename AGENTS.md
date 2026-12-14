# AGENTS.md

## Project Overview

SQL-backed IMAP mail storage for [go-imap v2](https://github.com/emersion/go-imap) and Maddy Mail Server. **Go 1.27** (`go.mod` pins `go 1.27.0`). SQLite and PostgreSQL backends, both using **go-jet** over `database/sql` plus goose migrations — there is no ORM.

Root package `maddystorage` (`components.go`, `config.go`, `container.go`, `new.go`) is the embeddable library: `New(Components, Config) (*Container, error)` wires usecases, searcher and locker; `Container.IMAP/Delivery/Manager/CLI` expose the adapters. `cmd/imapd` is a standalone server (stdlib `flag`); `cmd/imapctl` is the management CLI (urfave/cli).

## Architecture

Strict layering. **Never import up**, and `internal/` must not import `pkg/`:

```
cmd/                 → entrypoints: imapd (server), imapctl (CLI)
pkg/imap2/           → IMAP protocol adapter (go-imap v2 imapserver handlers)
pkg/delivery/        → delivery adapter (adds messages to folders)
pkg/managed/         → account/folder management API for embedding in maddy
pkg/cli/             → urfave/cli command tree (db, account, folder, quotas; `messages` is an empty placeholder)
internal/domain/     → entities, repo interfaces, usecases
internal/repository/ → SQL infra: committed go-jet bindings (jetdb/), migrations, tx helpers
internal/pkg/        → storeerrors, compress, repos (DI containers), repos/test (fixtures)
```

`service/` holds logic shared by more than one usecase or by adapters that cannot reach a repository directly. A service takes domain types and primitives, never its domain's usecase type, and is addressed by IDs — never by a folder path. It may hold repository interfaces; it must not be imported by them.

### Domain Modules (`internal/domain/`)

Uniform shape per domain: **entity** (`foo.go`), **repo interface** (`repo.go`), `repository/` implementations, `usecase/` orchestration.

- **account** — accounts; creating one auto-creates INBOX.
- **folder** — mailbox tree via `ParentID`/`Path`, `Entry` (message↔folder link carrying IMAP UID + ModSeq), `IMAPRepo` for UID/ModSeq counters, `Watcher` for polling changes, `recent/` per-folder `\Recent` tracking.
- **message** — recursive MIME `Part` tree; parts inline (≤8 KiB, `defaultInlineMaxPartSize`) or in a `blob.Store`; `searcher/` (`metaonly` SQL metadata + `scan` body-scanning composite).
- **changelog** — append-only event log.
- **quota** — limits/usages; enforcement sits inside the message write transaction.
- **blob** — `Store` interface (`store/fs`, `store/memory`, opt-in `store/s3`, `StubStore`) and content-hash `dedup`. Filesystem remains the default; S3 is constructed via root `NewS3Store` and requires an explicit `Components.Locker`.
- **locker** — `Locker` interface (`flock` filesystem, `memory`).
- **metadata** — `map[string]string` bag shared by entities.

Repository implementations split into `repository/core` (dialect-neutral conversion, DTOs, shared model usage), `repository/sqlite` and `repository/postgres` (statements only).

**Two non-obvious rules:**

- Repository packages must not import each other — not even the SQLite and PostgreSQL siblings. Duplicate the shared statement; see the note in `internal/domain/message/repository/postgres/doc.go`.
- Usecases must not reference each other, even indirectly — cross-domain work lives in one usecase given the repos it needs. This holds for production code; `usecase/*_test.go` files do compose sibling usecases to build a realistic stack, so grep results there are expected.

The PostgreSQL repositories import the **SQLite** generated model package `internal/repository/sqlite/jetdb/model`; PostgreSQL generates only `jetdb/table` (`-skip-model`). The model must stay type-compatible across dialects — `TestModelShape` (untagged, in `internal/repository/postgres`) guards it. Don't "fix" that import.

## Key Design Decisions

- **UUIDv7 everywhere** via the **Go standard library `uuid`** package (bare import `"uuid"`, `uuid.NewV7()`), not `github.com/google/uuid`. All entity IDs are time-sortable `uuid.UUID`.
- **ModSeq** (`folder.ModSeq` = `uint64`) orders changes per account for CONDSTORE.
- **Folder entries** join folders to messages with IMAP UID and ModSeq; one message can live in several folders.
- **Errors** in `internal/pkg/storeerrors/` (`LogicError`, `InternalError`, `AlreadyExistsError`, `NotExistsError`, `ValidationError`) are mapped to IMAP response codes by `pkg/imap2/error.go` with `errors.As`. Quota sentinels (`ErrQuotaExceeded`, `ErrMessageTooLarge`) are matched with `errors.Is`.
- **Transactions**: cross-repository work goes through `repos.Container.Tx(ctx, *TxOptions{ReadOnly, Isolation}, func(ctx, Repos) error)` — usecases call it with `nil` opts for read-write. Only `folder.Repo` additionally exposes its own `Tx(ctx, readOnly bool, func(r Repo) error)`. Always use the repo passed into the callback — nested transactions are unsupported and the callback-scoped repos must not be retained.
- Deduplication and compression are **off by default** (`Config.Deduplicate` disabled, `Compress.Algorithm` empty). `imapd` enables them with `-deduplicate` / `-compress none|zstd|lzw`. Dedup defaults: blake2b, 16 KiB minimum, attachments only.

## Build & Test

`Makefile` is the executable source of truth:

```sh
make imapd imapctl        # build binaries into bin/ (gitignored)
make unittest             # go test -count=1 ./...
make unittest-pg          # TEST_DB=postgres go test -count=1 ./...   (starts a container)
make imaptest             # go test -tags imaptest ./tests/imap2
make imaptest-pg          # TEST_DB=postgres go test -tags imaptest -count=1 ./tests/imap2
make test-compression     # imaptest suite with -test.compress=zstd
make test-deduplication   # imaptest suite with -test.deduplication
make test-full            # unittest imaptest unittest-pg imaptest-pg test-compression test-deduplication
make lint                 # golangci-lint run ./...   (config v2, goimports formatter)
make generate-jetdb       # regenerate committed go-jet bindings (needs docker for postgres)
```

Focused runs:

```sh
go test ./internal/domain/message/usecase/ -run TestAddMessage -v
go test ./tests/imap2/ -run TestAppendFetchWithCompression -count=1 -v
go test ./tests/imap2/ -run TestAppendFetchWithCompression -count=1 -test.db=postgres
go test -short ./...                                                # skips container-backed tests
```

Tests are untagged and pick a backend at **run time**. `go test -tags postgres ./...` only adds the dedicated `internal/repository/postgres` test suite; it does *not* select a backend. That suite has its own fixture and a differently named flag, `-test.pg-dsn` (not `-test.postgres-dsn`).

### Test flags

Declared in `internal/pkg/repos/test/testrepos.go`, `pgfixture`, `tests/imap2/utils/server.go`, and `internal/pkg/blobtest/fixture.go`:

| Flag | Env | Meaning |
|---|---|---|
| `-test.db=sqlite\|postgres` | `TEST_DB` | backend for shared fixtures (default sqlite) |
| `-test.sqlite-file` | — | use a file instead of in-memory SQLite; the log prints the temp dir |
| `-test.postgres-dsn` | `TEST_PG_DSN` | reuse an existing server instead of testcontainers |
| `-test.compress=none\|zstd\|lzw` | — | compress parts stored by the test server |
| `-test.deduplication` | — | force dedup on in every test server |
| `-test.imap-log` | — | log IMAP commands |
| `-test.imaptest`, `-test.imaptest-dir`, `-test.imaptest-rawlog` | — | scripted imaptest runs |
| `-test.blob-store=fs\|s3` | `TEST_BLOB_STORE` | backend for the shared blob fixture (default fs; the flag overrides the env var; `s3` uses an isolated mock bucket) |

**Gotcha:** these flags only exist in test binaries that link the declaring package (`internal/pkg/repos/test`, `pgfixture`, `tests/imap2/utils`, `internal/pkg/blobtest`). Passing e.g. `-test.db` or `-test.blob-store` to a package that does not link it fails with `flag provided but not defined`, which is exactly why the `TEST_DB` and `TEST_BLOB_STORE` env vars exist — use them with `./...`. Independent fixtures get their own directory or mock bucket; tests that need separate clients over shared objects use `blobtest.NewClients(t, n)`.

### Backends and build tags

SQLite driver is chosen by build tag in `internal/repository/sqlite/implementation_*.go`:

| Tags | Driver |
|---|---|
| *(none, CGo on)* | `mattn/go-sqlite3` (default) |
| `-tags modernc` | `modernc.org/sqlite` (pure Go) |
| `-tags turso` | `turso.tech/database/tursogo` (experimental; `cfg` params like cache/mmap are ignored) |
| `-tags no_sqlite` | stub that fails on open |

`CGO_ENABLED=0` alone does **not** build: `implementation_modernc.go` and `implementation_stub.go` both activate and redeclare `impl`/`open`. Pair it with `-tags modernc` (what CI does: `go test -tags modernc ./...`).

`internal/repository/postgres/deps.go` is a `//go:build postgres` file whose only job is to hold blank `pgx`/`testcontainers` imports so `go mod tidy` keeps them as direct requirements.

### imaptest

Requires an external `imaptest` binary (dovecot/imaptest releases); the test skips if it is neither passed nor on `PATH`. Scripted cases live in `tests/imap2/imaptest/tests/` (baseline), `tests-condstore/` (CONDSTORE/Dovecot-derived), and `broken-tests/` (not run). Test files are forced to CRLF by `.gitattributes` — keep that if editing them. Known parser limitations are listed in `tests/imap2/README.md`.

## go-jet code generation

Generated bindings are **committed**, not built: `internal/repository/sqlite/jetdb/{model,table}` and `internal/repository/postgres/jetdb/table`. They are marked `DO NOT EDIT`. Regenerate with `make generate-jetdb` (or `-sqlite` / `-postgres`) after changing a migration; the PostgreSQL target spawns its own `postgres:16-alpine` container on port 55436.

## Running a server manually

```sh
# SQLite
go run ./cmd/imapctl --sqlite /tmp/mail.db db migrations-up
go run ./cmd/imapctl --sqlite /tmp/mail.db account create foxcpp@maddy.test
mkdir -p /tmp/msgs                      # blob dir must already exist (os.OpenRoot)
go run ./cmd/imapd -listen 127.0.0.1:1143 -sqlite /tmp/mail.db -blobfs /tmp/msgs

# PostgreSQL
docker run -d --rm --name pgman -e POSTGRES_PASSWORD=pw -e POSTGRES_DB=maddy -p 55437:5432 postgres:16-alpine
DSN="host=127.0.0.1 port=55437 user=postgres password=pw dbname=maddy sslmode=disable"
go run ./cmd/imapctl --postgres "$DSN" db migrations-up
go run ./cmd/imapd -listen 127.0.0.1:1144 -postgres "$DSN" -blobfs /tmp/msgs
```

`imapd` uses stdlib `flag`, so options are single-dash. Exactly one of `-sqlite`/`-postgres` is required; both or neither is fatal. `imapd` also takes `-lockdir`, `-pprof` (serves `/debug/pprof` and `/debug/fgprof`), `-debug`. `imapctl` without `--blobfs` uses a stub blob store, which is fine for account/folder/quota commands.

Deployment and multi-process safety of the blob store (lock directory, dedup, retention, orphan sweeping) are documented in `docs/blob-store-locking.md` — read it before touching blob/cleanup code.

## Conventions

- **Constructors** are `NewFoo(args) (*Foo, error)`: validate, generate UUIDv7, set timestamps.
- **Test fixtures**: `testrepos.New(t)` for a DB + repo container; `utils.TestServer(t, opts...)` (in `tests/imap2/utils/server.go`) for a full in-memory IMAP server (memory blob stores, a `flock` locker rooted in `t.TempDir()`) with options `Dedup`, `Compress`, `BlobStoreWrap`, `LockerWrap`, `WithQuotas`. Suites that must run on both dialects use the `fixtureDialect` interface instead of duplicating tests.
- **Migrations**: goose, embedded via `//go:embed migrations/*.sql` in `internal/repository/{sqlite,postgres}/migrations/`. Applied by `imapctl db migrations-up` or `Cfg.MigrateOnOpen`.
- **Searcher**: `scan.New` composes `metaonly` (SQL) with content scanning; a caller-supplied `Components.Searcher` must decode compressed bodies itself or SEARCH BODY/HEADER silently misses matches.
- **Folder paths** use `/` (`folder.PathSeparator`); INBOX is always uppercased (`folder.FolderINBOX`); roles in `folder.Role` (`Trash` etc.).
- `go-imap/v2` is replaced with the `foxcpp/go-imap` fork in `go.mod`; protocol-level fixes may belong there, not here.
- Project-local skills `.opencode/skills/{imaptest-benchmarking,fgprof-walltime-profiling}` cover performance measurement.

<!-- REPOWISE_AGENTS:START — Do not edit below this line. Auto-generated by Repowise. -->
## Codebase Intelligence for maddy-storage (Repowise)

Last indexed: 2026-12-01 (commit f4d692e).

For any question about this codebase, call a Repowise tool first (get_answer for how/where/why questions, search_codebase for an identifier, get_context for callers or a file).
- Before a rename: `get_context(targets=["<symbol>"], include=["references"])`.
- Before changing how a file works: `get_why(targets=["<file>"])`.
- Noisy commands (tests, builds): `repowise distill <cmd>`.
- Settings: `repowise config list`, then `config explain <key>`.
- Record a decision you reasoned out: `repowise decision add --help`.

<!-- REPOWISE_AGENTS:END -->
