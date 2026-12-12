-- The test clones each source database owns (#255), recorded before
-- they are created. A clone count is decided at create time (a fixed
-- count, the detected test runner's workers, or the CPU count) and can
-- shrink later, so teardown cannot derive every clone a source ever
-- had from today's config; it used to list the server's databases by
-- the clone prefix instead. Teardown and recovery now drop exactly the
-- names recorded here and delete their rows; a name stays recorded
-- until a drop of it succeeds.
--
-- Lookups go by engine, connection and source; the primary key serves
-- the list and the exact-name delete.
CREATE TABLE test_clones (
    engine     TEXT    NOT NULL,
    connection TEXT    NOT NULL,
    source     TEXT    NOT NULL,
    name       TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (engine, connection, source, name)
) WITHOUT ROWID;
