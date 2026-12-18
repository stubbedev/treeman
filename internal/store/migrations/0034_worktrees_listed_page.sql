DROP INDEX idx_worktrees_active_page;
CREATE INDEX idx_worktrees_listed_page ON worktrees(id, repo_id, slug, branch, path, is_main, deleted_at, teardown_error)
    WHERE deleted_at IS NULL OR teardown_error IS NOT NULL;
