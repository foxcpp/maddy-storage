# AGENTS.md

## Project Overview

SQL-backed IMAP mail storage for [go-imap v2](https://github.com/emersion/go-imap) and Maddy Mail Server. Go 1.23+, SQLite (via GORM), with goose migrations.

## Architecture

Clean/hexagonal architecture with strict layering — **never** import up:

```
cmd/              → Entrypoints (imapd server, imapctl CLI)
pkg/imap2/        → IMAP protocol adapter (go-imap v2 imapserver handlers)
pkg/cli/          → CLI adapter (urfave/cli commands)
internal/domain/  → Business logic (entities, repos, usecases)
internal/repository/ → Shared DB infrastructure (GORM, migrations)
```

### Domain Modules (`internal/domain/`)

Each domain has the same structure: **entity** (`foo.go`), **repo interface** (`repo.go`), **repository/** implementations, **usecase/** orchestration.

- **account** — User accounts (ULID IDs). Creating an account auto-creates INBOX.
- **folder** — Mailbox folders with tree hierarchy via `ParentID`/`Path`. Contains `Entry` (message↔folder link with IMAP UID). Has `IMAPRepo` for UID/ModSeq counters and `Watcher` for polling changes.
- **message** — Messages with recursive MIME `Part` tree. Parts stored inline (≤8KB) or in external `blob.Store`.
- **changelog** — Append-only event log for account/folder/message changes.
- **blob** — `Store` interface for binary part storage (`fs` and `memory` implementations).
- **metadata** — Simple `map[string]string` key-value bag used across entities.

### Key Design Decisions

- **UUIDv7 everywhere** (`uuid`) for all entity IDs — time-sortable, no DB sequences.
- **ModSeq** (`folder.ModSeq` = `uint64`) for IMAP CONDSTORE — tracks change ordering per-account.
- **Folder entries** (`folder.Entry`) are the join between folders and messages, carrying IMAP UID and ModSeq. Messages can exist in multiple folders.
- **Error types** in `internal/pkg/storeerrors/` — use `NotExistsError`, `AlreadyExistsError`, `LogicError`, `ValidationError`. The IMAP layer (`pkg/imap2/error.go`) maps these to IMAP response codes via `errors.As`.
- **Repository interfaces** live in the domain package (e.g. `folder.Repo`), implementations in `repository/` subdirs. `sqlcommon` packages hold shared SQL logic; `sqlite` packages hold SQLite-specific bits.
- **Transactions**: Repos expose `Tx(ctx, readOnly, func(Repo) error)` — always use the `Repo` passed into the callback.

## Build & Test

```sh
# Build
go build ./cmd/imapd
go build ./cmd/imapctl

# Unit tests
go test ./...

# Integration IMAP tests (uses in-memory SQLite by default)
go test ./tests/imap2/...
# The same suite against PostgreSQL (untagged; selected at run time)
go test ./tests/imap2/... -test.db=postgres

# imaptest scripted tests (requires external imaptest binary)
go test -tags imaptest ./tests/imap2/ -test.imaptest=/path/to/imaptest
```

CGo vs non-CGo SQLite: both `mattn/go-sqlite3` (CGo) and `modernc.org/sqlite` (pure Go) are supported via build tags — see `implementation_cgo.go`/`implementation_modernc.go`.

It is possible to have SQLite file available for direct access if
`-test.sqlite-file`. Beginning of the log will contain a line like `temporary
directory: /tmp/TestConcurrentInvisibleAppendDeleteSeqnum3526411936/001` where
you can find and inspect test.db SQLite3 file. Note that the file exists only
while the test is running so you need to pause execution using debugger or
`time.Sleep` at the right point.

## Test server startup

It is possible to start a minimal IMAP server for manual testing. You need to
have a temporary directory to store messages and DB sqlite file.

```sh
# Initialize DB in /tmp/sqlite.db.
go run ./cmd/imapctl --sqlite /tmp/sqlite.db db migrations-up

# Create account foxcpp@maddy.test
go run ./cmd/imapctl --sqlite /tmp/sqlite.db account create foxcpp@maddy.test

# Start IMAP server on 127.0.0.1:1143.
go run ./cmd/imapd -listen 127.0.0.1:1143 -blobfs /tmp/msgs -sqlite /tmp/imapsql2.db
```

Then you can connect to 127.0.0.1:1143 using any tool or IMAP client and run
commands manually to verify behavior.

### PostgreSQL backend

`imapd` and `imapctl` accept exactly one backend: either a SQLite path
(`-sqlite` / `--sqlite`) or a PostgreSQL DSN (`-postgres` / `--postgres`).
Supplying both, or neither, is a fatal error naming both flags.

```sh
docker run -d --rm --name pgman -e POSTGRES_PASSWORD=pw -e POSTGRES_DB=maddy \
  -p 55437:5432 postgres:16-alpine
DSN="host=127.0.0.1 port=55437 user=postgres password=pw dbname=maddy sslmode=disable"

# Apply migrations (goose records them in goose_db_version).
go run ./cmd/imapctl --postgres "$DSN" db migrations-up

# Create account foxcpp@maddy.test
go run ./cmd/imapctl --postgres "$DSN" account create foxcpp@maddy.test

# Start IMAP server on 127.0.0.1:1144.
go run ./cmd/imapd -listen 127.0.0.1:1144 -blobfs /tmp/msgs2 -postgres "$DSN"
```

The test suites are untagged and select the backend at run time with
`-test.db=sqlite` (the default) or `-test.db=postgres`. The PostgreSQL fixture
starts a testcontainers `postgres:16-alpine` server and clones a migrated
template database per test; pass `-test.pg-dsn` to use an existing server
instead:

```sh
go test ./tests/imap2/ -count=1 -test.db=sqlite
go test ./tests/imap2/ -count=1 -test.db=postgres
go test ./tests/imap2/ -count=1 -test.db=postgres -test.pg-dsn="$DSN"
```

## Conventions

- **Constructor pattern**: `NewFoo(args) (*Foo, error)` validates and returns entity with generated ULID and timestamps.
- **Usecase structs** aggregate repo interfaces + config and are the only layer that orchestrates cross-domain logic (e.g. `messageusecase.Usecase` uses `folder.Repo`, `folder.IMAPRepo`, `message.Repo`, `blob.Store`, `changelog.Repo`).
- **IMAP adapter** (`pkg/imap2/`): `Backend` holds usecases; `session` holds per-connection state (`selectedMbox`). Error translation is centralized in `asIMAPError()`.
- **Test servers** (`tests/imap2/utils/server.go`): `TestServer(t)` wires all repos with in-memory SQLite + memory blob store for integration tests.
- **Searcher** has two strategies: `metaonly` (SQL-based metadata search) and `scan` (reads blob content). `scan.New()` composes both.
- **Migrations**: SQL files in `internal/repository/sqlite/migrations/`, auto-applied via goose on DB open.
- **Folder paths** use `/` separator (`folder.PathSeparator`). INBOX is always uppercased (use `folder.FolderINBOX` constant)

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
