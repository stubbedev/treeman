-- A `server: private` store used to be built again on the shared
-- server for every linked worktree in the background (the catch-up),
-- which recorded the worker databases it created in test_clones and
-- its fingerprints in template_db_built. A private server is now the
-- only home of those databases, so this queues every linked worktree
-- that existed before; the daemon drops what the catch-ups left on
-- the shared server for each one's private stores at start, and a
-- worktree leaves the queue once that succeeded.
CREATE TABLE catch_up_cleanup (
    worktree_id INTEGER NOT NULL PRIMARY KEY REFERENCES worktrees(id) ON DELETE CASCADE
) WITHOUT ROWID;

INSERT INTO catch_up_cleanup (worktree_id)
SELECT id FROM worktrees WHERE is_main = 0;
