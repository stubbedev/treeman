CREATE TABLE mysql_templates (
    fingerprint  TEXT    PRIMARY KEY,
    repo_id      INTEGER REFERENCES repos(id) ON DELETE SET NULL,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL
) WITHOUT ROWID;

CREATE INDEX idx_mysql_templates_repo_lru ON mysql_templates(repo_id, last_used_at);
CREATE INDEX idx_mysql_templates_lru ON mysql_templates(last_used_at);

CREATE TABLE pending_creates_new (
    kind       TEXT    NOT NULL CHECK (kind IN ('template', 'durable', 'restore_stage', 'template_datadir')),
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
