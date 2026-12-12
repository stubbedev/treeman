-- MySQL restore stages (#258) join the write-ahead record: a restore
-- writes its stage's base name here before it creates the stage's two
-- schemas and deletes the row once both are dropped. The reaper then
-- drops exactly the stages whose restore died or whose background drop
-- failed, instead of listing every schema on each server by prefix.
-- A stage name is unique across servers (creation time plus 64 random
-- bits), so a restore_stage row carries no connection: the reaper
-- probes every configured server for it.
--
-- SQLite cannot alter a CHECK constraint, so the table is rebuilt; it
-- holds only creates in flight or stranded, so the copy is small.
CREATE TABLE pending_creates_new (
    kind       TEXT    NOT NULL CHECK (kind IN ('template', 'durable', 'restore_stage')),
    engine     TEXT    NOT NULL,
    connection TEXT    NOT NULL,
    name       TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (kind, engine, connection, name)
) WITHOUT ROWID;

INSERT INTO pending_creates_new (kind, engine, connection, name, created_at)
SELECT kind, engine, connection, name, created_at FROM pending_creates;

DROP TABLE pending_creates;
ALTER TABLE pending_creates_new RENAME TO pending_creates;
