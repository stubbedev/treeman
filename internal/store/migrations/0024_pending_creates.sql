-- A write-ahead record of every engine-side namespace treeman is about
-- to create but has not recorded yet (#255): a snapshot template before
-- its snapshots row, a branch_scoped durable before its branch_durables
-- row. Each row is written in its own short transaction before the
-- create and deleted in the transaction that records the namespace.
-- A row that outlives its create names exactly what a crash may have
-- stranded, so the orphan probe and the untracked-durable reaper look up
-- those names instead of listing every schema on the server.
--
-- Rows only exist between a create and its record, plus the leftovers of
-- creates that died, which doctor --fix and the reaper clear, so the
-- table stays small. Lookups go by kind, then engine and connection,
-- then name: the primary key serves the list and the exact-key delete.
CREATE TABLE pending_creates (
    kind       TEXT    NOT NULL CHECK (kind IN ('template', 'durable')),
    engine     TEXT    NOT NULL,
    connection TEXT    NOT NULL,
    name       TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (kind, engine, connection, name)
) WITHOUT ROWID;

-- Serve "does a snapshots row name this template?" and "does any repo
-- track this durable?" for each pending row. The second also serves
-- ListAllDurableNamesByEngine, which scanned branch_durables.
CREATE INDEX idx_snapshots_template_name ON snapshots(template_name);
CREATE INDEX idx_branch_durables_engine_name ON branch_durables(engine, durable_name);
