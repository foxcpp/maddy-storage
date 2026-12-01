# Blob-store locking

Deduplicated external message parts can be shared by multiple messages. Writers
and the orphan-blob sweeper use advisory filesystem locks keyed by the **full
stored blob name**, including its namespace (for example, `dedup/<hash>`).
Writers hold those locks through reference commits; the orphan sweeper holds one
through its claim and unlink. Lock acquisition errors fail the operation rather
than allowing it to proceed without the lock.

**Current limitation:** message cleanup (`CleanDeleted` and
`CleanDanglingMessages`) also claims and deletes blobs, but its
`deleteMessagesWithBlobs` path does not acquire these locks. It can therefore
race a concurrent deduplicated write even when all processes use the same lock
directory. Do not rely on the locking protocol as a complete protection against
concurrent cleanup until that path is made lock-aware. Disabling deduplication
for new writes does not remove existing deduplicated blobs.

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
on existing directories or files.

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

The IMAP orphan sweep uses a one-hour grace period. SQLite tombstones have
one-second precision, so positive grace periods can be extended by up to one
second; actual deletion can happen later, when a sweep runs. A failed unlink
after a committed claim can leave an orphaned file without a tombstone; monitor
reclamation errors rather than assuming every claimed file was removed.
