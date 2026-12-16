-- setup_at is when a worktree's setup (dependency hooks and engine
-- prepare) first began. NULL means the worktree is dormant: only the
-- checkout, links, copies, ports and patches exist, so a branch switch
-- skips setup and a teardown has no databases to capture or drop.
-- Every row that predates the column was set up on create.
ALTER TABLE worktrees ADD COLUMN setup_at INTEGER;
UPDATE worktrees SET setup_at = created_at;
