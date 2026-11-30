-- +goose Up

-- A counter row that reaches zero is a tombstone: the blob it names is no longer
-- referenced and may be reclaimed once a grace period has passed. The grace period
-- exists so a concurrent writer that adopts the same content cancels the tombstone
-- before the file disappears.
--
-- The column is INTEGER (Unix seconds, UTC) rather than TIMESTAMP because
-- messages_external_id_counters is a STRICT table and STRICT accepts only the
-- INTEGER/REAL/TEXT/BLOB/ANY type names. unixepoch() keeps it independent of the
-- process timezone, unlike CURRENT_TIMESTAMP compared against a driver-formatted
-- timestamp string.
ALTER TABLE messages_external_id_counters ADD COLUMN pending_since INTEGER DEFAULT NULL;

-- Rows that reached zero before this migration have no stamp, and with NULL
-- meaning "unknown" the query would refuse to reclaim them forever. Stamp them at
-- upgrade time so genuine old garbage goes through the normal grace period. This
-- runs before the trigger below is recreated, so it is the only writer of the
-- column at this point.
UPDATE messages_external_id_counters
SET pending_since = unixepoch()
WHERE copies = 0 AND pending_since IS NULL;

-- Record when a row became reclaimable. Recreated rather than modified in place
-- because 00001 has already run wherever this migration will run.
DROP TRIGGER messages_external_id_counters_dec;
-- +goose StatementBegin
CREATE TRIGGER messages_external_id_counters_dec
    BEFORE DELETE ON message_parts
    FOR EACH ROW WHEN OLD.external_blob_id IS NOT NULL
BEGIN
    UPDATE messages_external_id_counters
    SET copies = copies - 1,
        pending_since = CASE WHEN copies - 1 = 0 THEN unixepoch() ELSE NULL END
    WHERE external_id = OLD.external_blob_id;
END;
-- +goose StatementEnd

-- +goose Down

DROP TRIGGER messages_external_id_counters_dec;
-- +goose StatementBegin
CREATE TRIGGER messages_external_id_counters_dec
    BEFORE DELETE ON message_parts
    FOR EACH ROW WHEN OLD.external_blob_id IS NOT NULL
BEGIN
    UPDATE messages_external_id_counters
    SET copies = copies - 1
    WHERE external_id = OLD.external_blob_id;
END;
-- +goose StatementEnd

ALTER TABLE messages_external_id_counters DROP COLUMN pending_since;
