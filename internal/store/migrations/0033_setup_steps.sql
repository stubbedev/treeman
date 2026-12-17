CREATE TABLE setup_steps (
    worktree_id INTEGER NOT NULL REFERENCES worktrees(id) ON DELETE CASCADE,
    step        TEXT    NOT NULL,
    inputs_hash TEXT    NOT NULL,
    ran_at      INTEGER NOT NULL,
    PRIMARY KEY (worktree_id, step)
) WITHOUT ROWID;
