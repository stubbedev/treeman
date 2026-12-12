-- Snapshot rows recorded before treeman stored a template's connection
-- (#261) all carry connection '', so GC, eviction and the orphan probe
-- dial the default server for templates that live on a named one. The
-- owning connection comes from the repo's config, which SQL cannot
-- read, so this queues every such row once and the daemon resolves
-- each at start: it recomputes the fingerprint for each connection the
-- repo configures the engine on, or takes the only one, and refuses
-- loudly when neither settles it. A resolved row leaves the queue in
-- the transaction that sets its connection; a deleted snapshot leaves
-- it by the cascade.
CREATE TABLE snapshot_connection_backfill (
    fingerprint TEXT NOT NULL PRIMARY KEY REFERENCES snapshots(fingerprint) ON DELETE CASCADE
) WITHOUT ROWID;

INSERT INTO snapshot_connection_backfill (fingerprint)
SELECT fingerprint FROM snapshots WHERE connection = '';
