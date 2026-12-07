-- +goose Up
-- +goose StatementBegin
CREATE TABLE accounts (
      id BLOB NOT NULL PRIMARY KEY,
      name TEXT NOT NULL UNIQUE,
      created_at INTEGER NOT NULL DEFAULT (unixepoch('now')),
      updated_at INTEGER NOT NULL DEFAULT (unixepoch('now')),
      namespace BLOB NOT NULL DEFAULT x'7b7d', -- {}

      UNIQUE(name)
) STRICT, WITHOUT ROWID;

CREATE TABLE account_quotas (
    account_id BLOB NOT NULL PRIMARY KEY
       REFERENCES accounts(id) ON DELETE CASCADE,

    max_message_size INTEGER DEFAULT NULL,
    max_message_count INTEGER DEFAULT NULL,
    max_total_size INTEGER DEFAULT NULL,

    updated_at INTEGER NOT NULL DEFAULT (unixepoch('now'))
) STRICT, WITHOUT ROWID;

CREATE TABLE account_quotas_usage (
    account_id BLOB NOT NULL PRIMARY KEY
      REFERENCES accounts(id) ON DELETE CASCADE,

    message_count INTEGER DEFAULT 0,
    total_size INTEGER DEFAULT 0,

    updated_at INTEGER NOT NULL DEFAULT (unixepoch('now'))
) STRICT, WITHOUT ROWID;

CREATE TABLE folders (
     id BLOB NOT NULL PRIMARY KEY,
     parent_id BLOB DEFAULT NULL
         REFERENCES folders(id)
             ON UPDATE CASCADE ON DELETE NO ACTION
             DEFERRABLE INITIALLY DEFERRED,
     account_id BLOB NOT NULL
         REFERENCES accounts(id)
             ON UPDATE CASCADE ON DELETE CASCADE,

     name TEXT NOT NULL DEFAULT 'INBOX',
     path TEXT NOT NULL DEFAULT 'INBOX',

     role TEXT DEFAULT NULL,
     subscribed INTEGER NOT NULL DEFAULT 1,
     sort_order INTEGER NOT NULL DEFAULT 1,

     meta BLOB NOT NULL DEFAULT x'7b7d', -- {}
     created_at INTEGER NOT NULL DEFAULT (unixepoch('now')),
     updated_at INTEGER NOT NULL DEFAULT (unixepoch('now')),

     UNIQUE(account_id, path),
     UNIQUE(parent_id, name),
     UNIQUE(account_id, role),
     CHECK(path LIKE '%/' || name OR path = name)
) STRICT, WITHOUT ROWID;

CREATE TABLE imap_folders(
    folder_id BLOB NOT NULL PRIMARY KEY
        REFERENCES folders(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    uid_validity INTEGER NOT NULL DEFAULT (abs(random())),
    uid_next INTEGER NOT NULL DEFAULT 1,
    highest_modseq INTEGER NOT NULL DEFAULT 1

    CHECK(uid_next > 0),
    CHECK(uid_validity > 0),
    CHECK(highest_modseq >= 1)
) WITHOUT ROWID;

CREATE TABLE messages (
      id BLOB NOT NULL PRIMARY KEY,
      date TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
      received_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
      total_size INTEGER NOT NULL DEFAULT 0,
      modseq INTEGER NOT NULL,
      created_at_modseq INTEGER NOT NULL,
      created_at INTEGER NOT NULL DEFAULT (unixepoch('now')),
      updated_at INTEGER NOT NULL DEFAULT (unixepoch('now')),
      meta BLOB NOT NULL DEFAULT x'7b7d', -- {}
      content BLOB NOT NULL DEFAULT x'7b7d',

    -- Denormalized copy of the root part envelope, extracted from content.
    -- Searcher queries and sorts reference these columns directly instead of
    -- calling json_extract(content, ...), which requires reading the blob.
    --
    -- These mirror json_extract's NULL-vs-value behaviour exactly: NULL means
    -- the JSON path is absent (no envelope, or an empty address list), while an
    -- empty string is a value that exists. The distinction is load-bearing --
    -- the searcher orders these NULLS FIRST, so collapsing "" into NULL would
    -- merge two sort groups.
    --
    -- envelope_date also keeps a zero date verbatim rather than dropping it:
    -- the sent-date sort must order it first, as the JSON text did. Filters
    -- NULLIF it away in favour of received_at.
    envelope_date TIMESTAMP DEFAULT NULL,
    from_addr TEXT DEFAULT NULL,
    from_name TEXT DEFAULT NULL,
    to_addr TEXT DEFAULT NULL,
    to_name TEXT DEFAULT NULL,
    cc_addr TEXT DEFAULT NULL
) WITHOUT ROWID;

-- Covering index for metadata lookups that allows skipping reading large columns meta and content.
CREATE INDEX messages_metadata_cover ON messages(id, modseq, total_size, updated_at);

-- Lets a sent-date filtered query be answered from the index alone. Without
-- it the planner still has to visit the messages row (and therefore the
-- content blob page), which makes reading envelope_date no cheaper than the
-- json_extract it replaced.
CREATE INDEX messages_envelope_date ON messages(envelope_date);

-- Sort keys for the envelope address fields. The searcher orders these with
-- NULLS FIRST, which SQLite serves directly from an ASC index.
CREATE INDEX messages_from_addr ON messages(from_addr);

CREATE TABLE folder_entries (
    folder_id BLOB NOT NULL
        REFERENCES folders(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    message_id BLOB DEFAULT NULL
        REFERENCES messages(id)
            ON UPDATE CASCADE ON DELETE SET NULL,

    uid INTEGER NOT NULL,
    modseq INTEGER NOT NULL,
    created_at_modseq INTEGER NOT NULL,
    deleted_at_modseq INTEGER DEFAULT NULL,

    created_at INTEGER NOT NULL DEFAULT (unixepoch('now')),
    deleted_at INTEGER DEFAULT NULL,

    UNIQUE(folder_id, uid),
    CHECK(uid > 0)
) STRICT;

CREATE INDEX folder_entries_message_id ON folder_entries(message_id);

-- Covers the ROW_NUMBER() windows in Watcher.Sync and seqNums (repo.go), which
-- partition by folder_id and order by uid. Putting uid second lets those
-- windows be read in index order, so the planner can skip the temp B-tree sort
-- and keep using the bloom-filter nested loop against the outer query. With
-- (folder_id, created_at_modseq, ...) instead, the ordered scan is impossible:
-- the planner adds "USE TEMP B-TREE FOR LAST TERM OF ORDER BY" and then gives up
-- on the bloom-filter join, rescanning the materialized window once per output
-- row. The remaining two columns let the window subqueries be answered from the
-- index alone.
CREATE INDEX folder_entries_modseq ON folder_entries(folder_id, uid, created_at_modseq, deleted_at_modseq);
CREATE INDEX folder_entries_modseq_deletes_first ON folder_entries(folder_id, uid, deleted_at_modseq, created_at_modseq);

CREATE TABLE modseq (
    account_id BLOB NOT NULL PRIMARY KEY
        REFERENCES accounts(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    modseq INTEGER NOT NULL DEFAULT 1
) STRICT, WITHOUT ROWID;

CREATE TABLE recent_uids (
    folder_id BLOB NOT NULL
        REFERENCES folders(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    uid INTEGER NOT NULL,
    modseq INTEGER NOT NULL,

    PRIMARY KEY(folder_id, uid)
) STRICT, WITHOUT ROWID;

CREATE TABLE message_flags (
    message_id BLOB NOT NULL
        REFERENCES messages(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    flag TEXT NOT NULL DEFAULT '',

    PRIMARY KEY(message_id, flag)
) STRICT, WITHOUT ROWID;

CREATE INDEX message_flags_lower ON message_flags(LOWER(flag), message_id);

CREATE TABLE message_parts (
    id BLOB NOT NULL PRIMARY KEY,
    message_id BLOB NOT NULL
        REFERENCES messages(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    order_ INTEGER NOT NULL DEFAULT 0,
    path TEXT NOT NULL DEFAULT '1',
    content BLOB NOT NULL DEFAULT x'7b7d', -- {}
    compress_info BLOB NOT NULL DEFAULT x'7b7d', -- {}
    inline BLOB DEFAULT NULL,
    external_blob_id TEXT DEFAULT NULL,

    UNIQUE(message_id, path)
) STRICT, WITHOUT ROWID;

CREATE TABLE messages_external_id_counters (
    external_id TEXT NOT NULL PRIMARY KEY,
    copies INTEGER NOT NULL DEFAULT 1,
    pending_since INTEGER DEFAULT NULL,

    CHECK(copies >= 0)
) STRICT, WITHOUT ROWID;
CREATE UNIQUE INDEX messages_external_id_counters_pending_delete
    ON messages_external_id_counters(external_id)
    WHERE copies = 0;

-- Append-only event log. No foreign keys on purpose: entries must outlive
-- the account/folder/message they describe (e.g. 'account.deleted').
CREATE TABLE changelog_entries (
    at INTEGER NOT NULL DEFAULT (unixepoch('now')),
    type TEXT NOT NULL,

    account_id BLOB NOT NULL,
    folder_id BLOB DEFAULT NULL,
    message_id BLOB DEFAULT NULL,

    meta BLOB NOT NULL DEFAULT x'7b7d', -- {}
    data BLOB DEFAULT NULL
) STRICT;
CREATE INDEX changelog_entries_account_at ON changelog_entries(account_id, at);
CREATE INDEX changelog_entries_folder_at ON changelog_entries(folder_id, at)
    WHERE folder_id IS NOT NULL;
CREATE INDEX changelog_entries_message_at ON changelog_entries(message_id, at)
    WHERE message_id IS NOT NULL;

-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER messages_external_id_counters_inc
    BEFORE INSERT ON message_parts
    FOR EACH ROW WHEN NEW.external_blob_id IS NOT NULL
BEGIN
    INSERT INTO messages_external_id_counters(external_id)
    VALUES (NEW.external_blob_id)
        ON CONFLICT (external_id) DO
    UPDATE SET copies = copies + 1;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER messages_external_id_counters_dec
    BEFORE DELETE ON message_parts
    FOR EACH ROW WHEN OLD.external_blob_id IS NOT NULL
BEGIN
    UPDATE messages_external_id_counters
    SET copies = copies - 1,
        pending_since = CASE WHEN copies - 1 = 0 THEN unixepoch('now') END
    WHERE external_id = OLD.external_blob_id;
END;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE changelog_entries;

DROP TABLE messages_external_id_counters;

DROP TABLE message_parts;
DROP TABLE message_flags;
DROP TABLE folder_entries;
DROP TABLE recent_uids;
DROP TABLE messages;

DROP TABLE folders;
DROP TABLE accounts;

-- +goose StatementEnd
