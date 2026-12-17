# Blob-store locking

Deduplicated external message parts can be shared by multiple messages. Writers
and the orphan-blob sweeper use advisory filesystem locks keyed by the **full
stored blob name**, including its namespace (for example, `dedup/<hash>`).
Writers hold those locks through reference commits; the orphan sweeper holds one
through its claim and unlink. Lock acquisition errors fail the operation rather
than allowing it to proceed without the lock.

Message cleanup (`CleanDeleted`, reached through EXPUNGE, and
`CleanDanglingMessages`) follows the same protocol. It first commits message
deletion, leaving the reference counters as tombstones, and only then locks each
distinct external name, claims it with a single conditional delete that requires
`copies = 0`, and unlinks the file while still holding that lock. A concurrent
writer that adopts the name after the claim sees no counter row to adopt, and one
that committed its reference earlier keeps `copies > 0`, so the claim matches
nothing. The lock, not the counter, is what serialises the two; the counter is
the backstop for references that were already committed. Neither case unlinks a
blob a committed message still references.

## What cleanup can and cannot guarantee

- Cleanup deletes a message only when no `folder_entries` row references it.
  Expiring one folder's soft-deleted entry never removes a message still used by
  another folder or account, so `MOVE` and `COPY` results survive the expiry of
  their source entry.
- Expiring entries and message ownership are decided in one write transaction:
  the expired tombstones are purged and only then are unreferenced messages
  deleted. Rows whose `message_id` was already cleared by earlier damage are
  still purged, so a sweep always makes progress.
- Blob reclamation covers only the parts of messages that transaction actually
  deleted. A message kept alive by another entry keeps its blob.
- The claim is committed before the unlink. If the process dies between the two,
  or the unlink itself fails and restoring the tombstone also fails, the file
  can remain on disk with no counter row. It is then untracked: no later sweep
  will find it. Monitor reclamation errors; a committed claim is not a guarantee
  that the file was removed.
- EXPUNGE delivery is not retained indefinitely. `CleanDeleted` permanently
  purges expired `folder_entries` tombstones, and `Watcher.Sync` reports only
  entries that still join a `messages` row. A session must therefore poll or be
  in IDLE within the one-hour `deletedEntryRetention` so it observes the deletion
  before the tombstone is purged; a client that stays away longer will never
  receive that EXPUNGE, because the row it would be derived from is gone. Such a
  client has to resynchronise the mailbox, for example by re-selecting it,
  instead of relying on an incremental update.
- Cleanup also cannot undo a successful unlink. If another message's reference
  to the same blob existed but was not visible to the conditional claim — for
  example because a writer published a reference without taking the lock — the
  file is gone while the reference remains. Correctness relies on every writer
  taking the locks described here.


## Configuration and deployment

Every writer and reclaimer sharing a blob store must use the lock-aware
implementation and the **same underlying lock directory**, including delivery
processes and maintenance tools. Old binaries and other tools that do not take
the locks can still race with lock-aware processes. Upgrade all participants
before relying on the protocol; process-local test lockers do not coordinate
independent processes.

Both `imapd` and `imapctl` accept `-lockdir <path>`. With `-blobfs` and no
override, each resolves the blob root to an absolute, cleaned path and appends
`.locks`: `/srv/mail/blobs` uses `/srv/mail/blobs.locks`. Explicit lock paths are
also made absolute and cleaned. Relative paths depend on the process working
directory; aliases, symlinks, containers and mount namespaces must still resolve
to the same underlying directory. Use a dedicated directory outside the blob
namespace, inaccessible to untrusted writers, and ensure all participating
processes have permission to use it. The locker creates missing directories
with mode `0700` and lock files with mode `0600`; it does not change permissions
on existing directories or files. Because of that, separate Unix users cannot
share these lock files merely by having access to the directory: the `0700`
directory and `0600` files belong to whichever user created them, and a second
user either cannot traverse the directory or cannot open the existing lock file
for writing. Processes running as different users need the directory and files
prepared with a shared group and permissive-enough modes beforehand, or they
must run as the same user.

For example, set the same explicit directory in both commands:

```sh
imapd -sqlite /srv/mail/mail.db -blobfs /srv/mail/blobs -lockdir /srv/mail/blob-locks
imapctl -sqlite /srv/mail/mail.db -blobfs /srv/mail/blobs -lockdir /srv/mail/blob-locks account list
```

`imapd` requires `-blobfs`. For metadata-only `imapctl` use without `-blobfs`,
the blob store is a stub and the default lock directory is
`<os.UserCacheDir()>/maddy-storage/blob-locks`; if the cache directory lookup
fails, it is `<os.TempDir()>/maddy-storage-locks`. These defaults may differ
between users or environments and do not automatically match the blob-root
default. Set `-lockdir` explicitly if the operation must coordinate with other
participants.

Library callers of `NewUsingSQLite` must set `SQLiteConfig.LockDir` themselves;
an empty value is rejected. Deduplication is disabled by default. `imapd` can
enable it with `-deduplicate`, while library users can enable it in a copy of
`DefaultsSQLite`.

Cross-process coordination requires reliable `flock` semantics on the lock
filesystem. Unreliable network-filesystem `flock` and cross-host sharing are
unsupported. The filesystem locker is unavailable on platforms without the
supported Unix implementation.

### S3 blob store (opt-in)

`imapd` and `imapctl` do not expose S3 flags yet; library callers construct the
store with `maddystorage.NewS3Store` and pass it as
`Components.MessageBlobStore`. The bucket must be provisioned externally and is
never created by the store. Set `Components.Locker` explicitly as well: default
locker selection only knows filesystem and stub stores, so an S3 store with an
unset locker is rejected.

```go
blobs, err := maddystorage.NewS3Store(maddystorage.S3StoreConfig{
    Endpoint:  "s3.example.com", // host[:port], no scheme
    Secure:    true,             // TLS; plain HTTP only for local testing
    Region:    "us-east-1",
    Bucket:    "mail-blobs",     // must already exist
    Prefix:    "prod/",
    CredsType: maddystorage.S3CredsIAM,
})
if err != nil {
    // handle error
}

locks, err := maddystorage.NewFSLocker("/srv/mail/blob-locks")
if err != nil {
    // handle error
}

container, err := maddystorage.New(maddystorage.Components{
    DB:               db,
    TempBlobStore:    temp, // filesystem store for dedup fallback staging
    MessageBlobStore: blobs,
    Locker:           locks,
    Auth:             auth,
}, cfg)
```

`CredsType` accepts `S3CredsAccessKey` (default when empty; requires
`AccessKey` and `SecretKey`), `S3CredsFileMinio`, `S3CredsFileAWS`, and
`S3CredsIAM`. Keep credentials out of logs and configuration files with
untrusted readers.

Publication uses `If-None-Match: *` on the final single PUT and on multipart
completion. Only S3-compatible endpoints that enforce this condition are
supported; an endpoint that ignores it or rejects conditional requests is not.
There is no unconditional PUT fallback. The `Create` HEAD check is only a fast
path; an endpoint smoke test can detect missing conditional-write support but
does not prove distributed workflow safety. A confirmed `412` is reported as
`maddystorage.ErrBlobExists`; a generic `409` is an ordinary failure, not
proof of an existing blob. A transport failure after the publishing request
may have reached the server is `maddystorage.ErrBlobPublicationUnknown` and is
never treated as `ErrBlobExists` or as permission to delete the final key.
Library callers match these with `errors.Is`; the sentinel values are identical
to the internal `blob` package errors. Missing keys are distinguished from
missing-bucket and permission errors.

The required bucket permissions are:

- `s3:ListBucket` for the bucket-existence HEAD used to distinguish a free key
  from a missing bucket.
- `s3:GetObject` for the `Create` HEAD fast path and for `Open` GET requests.
- `s3:PutObject` for the conditional PUT and for multipart publication: on AWS,
  `s3:PutObject` authorizes `CreateMultipartUpload`, `UploadPart`, and
  `CompleteMultipartUpload` (there are no separate IAM actions with those
  names); S3-compatible providers that expose separately named multipart
  permissions also need those actions allowed.
- `s3:AbortMultipartUpload` for best-effort cleanup of failed multipart
  sessions.
- `s3:DeleteObject` for blob deletion by normal cleanup and orphan reclamation.

The bucket policy must also permit conditional `If-None-Match: *` requests.

Each writer spools bytes to a private seekable temporary file in the process
temporary directory (`TMPDIR`, mode `0600`) and publishes only on `Close`.
Plan local disk capacity for concurrent in-flight writes; the dedup copy
fallback can also hold the same payload in `TempBlobStore` while copying, so a
filesystem temp store may double local usage during upload. Spool removal is
attempted on every terminal `Close`/`Abort` path; a crash or cleanup failure can
leave spool files behind. Cleanup failure after confirmed publication does not
fail the publication. Objects above the multipart threshold (16 MiB by default)
are uploaded as private multipart parts and conditionally completed. Failed
part uploads and failed completions make a bounded best-effort abort,
independent of request cancellation; a crash or failed abort can leave an
incomplete multipart upload. Configure a bucket lifecycle rule to abort
incomplete multipart uploads after a suitable delay. Do not use object
expiration lifecycle rules for live blob keys: SQL references and orphan
reclamation own object lifetime.

For an ambiguous publication of a deduplicated hash key, message staging fails
without committing a reference and, while holding the name lock, registers a
zero-reference possible orphan (bounded cleanup independent of request
cancellation). Registration failure does not obscure the publication error,
and a retry before reclamation can adopt the existing object. Non-deduplicated
unknown outcomes return upstream as write failures with no hash-key recovery.
This is best effort: a late commit after the tombstone is swept, a crash, or a
failed registration can leave an untracked object, and there is no durable
reconciliation. Cleanup failure after a confirmed publication is not a
publication failure. Monitor reclamation and registration errors.

Conditional writes only serialize one occupied object key; they do not protect
SQL reference commits from cleanup. Every writer, delivery process, and
reclamation/maintenance tool sharing the bucket and SQL metadata must use the
same effective locker and lock namespace described above. The current
filesystem locker does not provide cross-host coordination, and unreliable
network-filesystem `flock` remains unsupported; do not share S3 metadata across
hosts relying on conditional writes alone. Library users must supply a shared
`Components.Locker` and keep `TempBlobStore` and dedup/recovery behavior
coordinated with the same lock directory.

## Lock-file lifecycle and capacity

Lock-file existence does not mean a lock is held: the kernel releases locks
when a process exits. Files persist for distinct blob names, however, so plan
capacity and monitor both disk usage and inode consumption in the lock
directory.

**Never unlink lock files while any participating process may be holding or
waiting for a lock.** Removing a file can split contenders across different
inodes and defeat mutual exclusion. Clean up lock files only after *all* writers,
reclaimers, and other participating processes have stopped; do not restart them
until cleanup is complete.

The IMAP orphan sweep uses a one-hour grace period, the same retention
`CleanDeleted` applies to expired folder entries before they are purged. The two
timestamps do not have the same resolution. An orphan tombstone is stamped in
`pending_since` by `unixepoch()`, which is whole seconds, so a positive grace
period can be extended by up to one second; both the selection and the claim use
a strict comparison, so the cutoff second itself is never reclaimed. Folder-entry
retention compares `deleted_at`, which is written in milliseconds, so its cutoff
is exact to the millisecond and the one-hour retention is not extended. In both
cases actual deletion can happen later, when a sweep runs. A failed unlink after
a committed claim can leave an orphaned file without a tombstone; monitor
reclamation errors rather than assuming every claimed file was removed.
