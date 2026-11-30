-- A MySQL database with `ephemeral_server` that a prepare could not
-- serve from the shared server in time is served by a private mysqld
-- booted on a reflink copy of a template datadir until the shared
-- server holds its source and test clones. One row per such database
-- of a worktree, keyed like template_db_built by the rendered source
-- database name. served_db is that database's name inside the private
-- server. Patches render `{db:<i>}`, `{db_host:<i>}` and `{db_port:<i>}`
-- from it, and the daemon stops the container and removes the datadir once
-- the shared server has caught up.
CREATE TABLE ephemeral_servers (
    worktree_id INTEGER NOT NULL REFERENCES worktrees(id) ON DELETE CASCADE,
    db_key      TEXT    NOT NULL,
    served_db   TEXT    NOT NULL,
    engine_bin  TEXT    NOT NULL,
    container   TEXT    NOT NULL,
    host        TEXT    NOT NULL,
    port        INTEGER NOT NULL,
    datadir     TEXT    NOT NULL,
    fingerprint TEXT    NOT NULL,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (worktree_id, db_key)
);
