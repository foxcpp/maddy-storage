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
