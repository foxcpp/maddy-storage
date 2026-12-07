-- +goose Up
-- +goose StatementBegin
CREATE TABLE accounts (
      id bytea NOT NULL PRIMARY KEY,
      name text NOT NULL UNIQUE,
      created_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),
      updated_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),
      namespace bytea NOT NULL DEFAULT '\x7b7d', -- {}

      UNIQUE(name)
);

CREATE TABLE account_quotas (
    account_id bytea NOT NULL PRIMARY KEY
       REFERENCES accounts(id) ON DELETE CASCADE,

    max_message_size bigint DEFAULT NULL,
    max_message_count bigint DEFAULT NULL,
    max_total_size bigint DEFAULT NULL,

    updated_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint)
);

CREATE TABLE account_quotas_usage (
    account_id bytea NOT NULL PRIMARY KEY
      REFERENCES accounts(id) ON DELETE CASCADE,

    message_count bigint DEFAULT 0,
    total_size bigint DEFAULT 0,

    updated_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint)
);

CREATE TABLE folders (
     id bytea NOT NULL PRIMARY KEY,
     parent_id bytea DEFAULT NULL
         REFERENCES folders(id)
             ON UPDATE CASCADE ON DELETE NO ACTION
             DEFERRABLE INITIALLY DEFERRED,
     account_id bytea NOT NULL
         REFERENCES accounts(id)
             ON UPDATE CASCADE ON DELETE CASCADE,

     name text NOT NULL DEFAULT 'INBOX',
     path text NOT NULL DEFAULT 'INBOX',

     role text DEFAULT NULL,
     subscribed bigint NOT NULL DEFAULT 1,
     sort_order bigint NOT NULL DEFAULT 1,

     meta bytea NOT NULL DEFAULT '\x7b7d', -- {}
     created_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),
     updated_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),

     UNIQUE(account_id, path),
     UNIQUE(parent_id, name),
     UNIQUE(account_id, role),
     CHECK(path LIKE '%/' || name OR path = name)
);

CREATE TABLE imap_folders(
    folder_id bytea NOT NULL PRIMARY KEY
        REFERENCES folders(id) ON UPDATE CASCADE ON DELETE CASCADE,
    uid_validity bigint NOT NULL DEFAULT (floor(random() * 2147483646)::bigint + 1),
    uid_next bigint NOT NULL DEFAULT 1,
    highest_modseq bigint NOT NULL DEFAULT 1,

    CHECK(uid_next > 0),
    CHECK(uid_validity > 0),
    CHECK(highest_modseq >= 1)
);

CREATE TABLE messages (
      id bytea NOT NULL PRIMARY KEY,
      date timestamp NOT NULL DEFAULT (now() AT TIME ZONE 'utc'),
      received_at timestamp NOT NULL DEFAULT (now() AT TIME ZONE 'utc'),
      total_size bigint NOT NULL DEFAULT 0,
      modseq bigint NOT NULL,
      created_at_modseq bigint NOT NULL,
      created_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),
      updated_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),
      meta bytea NOT NULL DEFAULT '\x7b7d', -- {}
      content bytea NOT NULL DEFAULT '\x7b7d',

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
    envelope_date timestamp DEFAULT NULL,
    from_addr text DEFAULT NULL,
    from_name text DEFAULT NULL,
    to_addr text DEFAULT NULL,
    to_name text DEFAULT NULL,
    cc_addr text DEFAULT NULL
);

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

-- Date-only SENTON/SENTSINCE/SENTBEFORE/SENTBEFORE comparisons.
--
-- The searcher compares calendar days, not instants: both sides are cast to
-- date (metaonlypostgres.DateOnlyGtEq/DateOnlyLt), and the sent-date side is
-- the COALESCE(NULLIF(envelope_date, zero), received_at) fallback. A plain
-- index on envelope_date cannot serve either expression, so without this one
-- the planner falls back to a sequential scan that evaluates the cast for
-- every message. Measured on this Task 16 work: 50000 messages, one folder of
-- 5000 entries, single-day SENTSINCE/SENTBEFORE -> 1500 shared buffers and
-- 8.5 ms sequential; with the index below, 255 buffers and 0.35 ms. The
-- received-at-only form benefits identically from the second index.
--
-- The expressions are written exactly as the kernel emits them. A functional
-- index is matched against the query text, not semantically: naming a
-- different sentinel, or omitting the outer cast, silently disables it.
CREATE INDEX messages_sent_date ON messages ((COALESCE(NULLIF(envelope_date, timestamp '0001-01-01 00:00:00'), received_at)::date));
CREATE INDEX messages_received_date ON messages ((received_at::date));

CREATE TABLE folder_entries (
    folder_id bytea NOT NULL
        REFERENCES folders(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    message_id bytea DEFAULT NULL
        REFERENCES messages(id)
            ON UPDATE CASCADE ON DELETE SET NULL,

    uid bigint NOT NULL,
    modseq bigint NOT NULL,
    created_at_modseq bigint NOT NULL,
    deleted_at_modseq bigint DEFAULT NULL,

    created_at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),
    deleted_at bigint DEFAULT NULL,

    UNIQUE(folder_id, uid),
    CHECK(uid > 0)
);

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
    account_id bytea NOT NULL PRIMARY KEY
        REFERENCES accounts(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    modseq bigint NOT NULL DEFAULT 1
);

CREATE TABLE recent_uids (
    folder_id bytea NOT NULL
        REFERENCES folders(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    uid bigint NOT NULL,
    modseq bigint NOT NULL,

    PRIMARY KEY(folder_id, uid)
);

CREATE TABLE message_flags (
    message_id bytea NOT NULL
        REFERENCES messages(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    flag text NOT NULL DEFAULT '',

    PRIMARY KEY(message_id, flag)
);

CREATE INDEX message_flags_lower ON message_flags(LOWER(flag), message_id);

CREATE TABLE message_parts (
    id bytea NOT NULL PRIMARY KEY,
    message_id bytea NOT NULL
        REFERENCES messages(id)
            ON UPDATE CASCADE ON DELETE CASCADE,
    order_ bigint NOT NULL DEFAULT 0,
    path text NOT NULL DEFAULT '1',
    content bytea NOT NULL DEFAULT '\x7b7d', -- {}
    compress_info bytea NOT NULL DEFAULT '\x7b7d', -- {}
    inline bytea DEFAULT NULL,
    external_blob_id text DEFAULT NULL,

    UNIQUE(message_id, path)
);

CREATE TABLE messages_external_id_counters (
    external_id text NOT NULL PRIMARY KEY,
    copies bigint NOT NULL DEFAULT 1,
    pending_since bigint DEFAULT NULL,

    CHECK(copies >= 0)
);
CREATE UNIQUE INDEX messages_external_id_counters_pending_delete
    ON messages_external_id_counters(external_id)
    WHERE copies = 0;

-- Append-only event log. No foreign keys on purpose: entries must outlive
-- the account/folder/message they describe (e.g. 'account.deleted').
CREATE TABLE changelog_entries (
    at bigint NOT NULL DEFAULT (floor(extract(epoch from now()))::bigint),
    type text NOT NULL,

    account_id bytea NOT NULL,
    folder_id bytea DEFAULT NULL,
    message_id bytea DEFAULT NULL,

    meta bytea NOT NULL DEFAULT '\x7b7d', -- {}
    data bytea DEFAULT NULL
);
CREATE INDEX changelog_entries_account_at ON changelog_entries(account_id, at);
CREATE INDEX changelog_entries_folder_at ON changelog_entries(folder_id, at)
    WHERE folder_id IS NOT NULL;
CREATE INDEX changelog_entries_message_at ON changelog_entries(message_id, at)
    WHERE message_id IS NOT NULL;

-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION messages_external_id_counters_inc() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO messages_external_id_counters (external_id, copies)
    VALUES (NEW.external_blob_id, 1)
    ON CONFLICT (external_id) DO UPDATE
    SET copies = messages_external_id_counters.copies + 1;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER messages_external_id_counters_inc_trg
    BEFORE INSERT ON message_parts
    FOR EACH ROW WHEN (NEW.external_blob_id IS NOT NULL)
    EXECUTE FUNCTION messages_external_id_counters_inc();
-- +goose StatementEnd

-- Sample the grace-period stamp with floor(), never with a bare cast.
--
-- numeric::bigint ROUNDS in PostgreSQL (1796300410.93 becomes 1796300411),
-- while SQLite's unixepoch('now') truncates. A rounded stamp can therefore sit
-- up to one second in the future, and because every grace-period comparison is
-- strict (<) the tombstone becomes invisible to a cutoff of "now + 1 s" and is
-- never reclaimed. All epoch defaults in this file use floor() for the same
-- reason.
-- +goose StatementBegin
CREATE FUNCTION messages_external_id_counters_dec() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE messages_external_id_counters
    SET copies = copies - 1,
        pending_since = CASE WHEN copies - 1 = 0 THEN floor(extract(epoch from now()))::bigint ELSE NULL END
    WHERE external_id = OLD.external_blob_id;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER messages_external_id_counters_dec_trg
    BEFORE DELETE ON message_parts
    FOR EACH ROW WHEN (OLD.external_blob_id IS NOT NULL)
    EXECUTE FUNCTION messages_external_id_counters_dec();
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

DROP TABLE modseq;
DROP TABLE imap_folders;
DROP TABLE account_quotas_usage;
DROP TABLE account_quotas;
DROP TABLE folders;
DROP TABLE accounts;

DROP FUNCTION messages_external_id_counters_dec();
DROP FUNCTION messages_external_id_counters_inc();

-- +goose StatementEnd
