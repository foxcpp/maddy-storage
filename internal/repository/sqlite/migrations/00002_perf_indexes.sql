-- +goose Up
-- Performance indexes for the read paths that dominate IMAP command latency.
-- Measured on a 261k-message store (see docs/imapd-performance-report.md §6b):
-- these three indexes take H1 (Watcher.Sync) 2.2x, H2 (CurrentModSeq) 2.3x,
-- H3 (EXPUNGE search) 2.7x, H6 (STATUS) 2.3x, H8 (entries by message_id) 6.9x.
-- Total cost is ~38 MB and ~1.4 s of build time for 261k messages.

-- +goose StatementBegin
-- messages.content/meta are inline, so the table is ~1.7 KB per row and a
-- primary-key lookup by id reads a whole page. Every hot query only needs
-- modseq/total_size/updated_at, which this index holds, so the lookups become
-- covering index probes (~4k pages instead of ~104k).
CREATE INDEX messages_cover ON messages(id, modseq, total_size, updated_at);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX folder_entries_message ON folder_entries(message_id);
-- +goose StatementEnd

-- +goose StatementBegin
-- Flag filters are emitted as LOWER(flag) IN (...), which cannot use the
-- (message_id, flag) primary key. Indexing the expression keeps the queries
-- unchanged and turns the correlated subquery into a covering index probe.
CREATE INDEX message_flags_lower ON message_flags(LOWER(flag), message_id);
-- +goose StatementEnd

-- +goose StatementBegin
PRAGMA optimize=0x10002;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX messages_cover;
DROP INDEX folder_entries_message;
DROP INDEX message_flags_lower;
PRAGMA optimize=0x10002;
-- +goose StatementEnd
