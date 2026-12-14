maddy-storage
================

Versatile message storage backend for go-imap v2 and Maddy Mail Server.

* IMAP4rev2-compatible (`pkg/imap2`)
* Supported IMAP extensions: CONDSTORE, QUOTA, UIDPLUS, ESEARCH, SEARCH-RES, LIST-EXTENDED, LIST-STATUS, MOVE, 
  STATUS-SIZE, UNSELECT, IDLE, CONDSTORE, CREATE-SPECIAL-USE.
* SMTP-compatible atomic delivery interface (`pkg/delivery`).
* Thin management API (`pkg/managed`).
* Optional: Message content hash-based attachment deduplication.
* Optional: Message content compression (supported algorithms: Zstd, LZW).
* Supported databases: SQlite (libsqlite3 or modernc.org/sqlite3), PostgreSQL (pgx driver).
* Supported message content storage: filesystem (`NewFSStore`, default). Optional opt-in S3-compatible storage (`NewS3Store`; requires an explicit `Components.Locker`, see `docs/blob-store-locking.md`).
* Supported locking mechanisms: Unix flock (`NewFSLocker`).

Initialization
----------------

`maddystorage.Container` is library API facade, initialize it via `maddystorage.New` then 
use methods to obtain needed adapter instances (`c.IMAP()` for go-imap v2 backend, etc).

Recommended defaults for configuration (`maddystorage.Config`) are provided by `maddystorage.Default()` function.

You should provide `maddystorage.Components` populated with initialized DB implementation,
temporary and persistenb blob store implementation.

See `cmd/imapd` and `cmd/imapctl` for usage example.

Optional features
-------------------

### Attachment deduplication

Enabled via `maddystorage.Config.Deduplicate.Enabled`. 

You must have a working flock implementation for the FS of the directory used for `NewFSLocker`. Broken flock 
implementation (on some network FSs) WILL eventually lead to data loss.

Default settings deduplicate only attachments (identified by `Content-Disposition`) larger than 16 KiB.

### Message compression

Enabled by setting algorithm other than `None` to `maddystorage.Config.Compress.Algorithm`.

Message compression settings are persistent, previously compressed messages stay compressed, 
`Config` only affects how new messages are handled.

Custom dictionaries can be used for Zstd, obtained by running `zstd --train`.

License
---------

GPLv3.

Contributing
--------------

[maddy contributing guidelines](https://github.com/foxcpp/maddy/blob/master/.github/CONTRIBUTING.md) apply.