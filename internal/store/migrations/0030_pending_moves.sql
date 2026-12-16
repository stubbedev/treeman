CREATE TABLE pending_creates_new (
    kind       TEXT    NOT NULL CHECK (kind IN ('template', 'durable', 'restore_stage', 'template_datadir', 'move')),
    engine     TEXT    NOT NULL,
    connection TEXT    NOT NULL,
    name       TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    detail     TEXT,
    PRIMARY KEY (kind, engine, connection, name)
) WITHOUT ROWID;

INSERT INTO pending_creates_new (kind, engine, connection, name, created_at)
SELECT kind, engine, connection, name, created_at FROM pending_creates;

DROP TABLE pending_creates;
ALTER TABLE pending_creates_new RENAME TO pending_creates;
