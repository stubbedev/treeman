# Snapshots & frameworks

## Snapshot cache + GC

Each `prepare` run fingerprints the **content** that determines a
template DB — the engine + engine version, the dump's content hash, and
the content hashes (BLAKE3) of the migration files and lockfiles — into
a single key. It deliberately excludes the source-DB name and the
detected framework, so one cached template is reused across every
worktree and branch whose inputs match. If a row with that key exists
in the SQLite `snapshots` table AND the template DB still exists on the
engine, treeman skips the cold rebuild and `CREATE DATABASE … TEMPLATE`
/ `INSERT … SELECT`s into the test clones directly.

Cache-hit vs cold-build is derived purely from those hashes — there is
no `on: rebuild` knob. To force a rebuild, change an input.

A MySQL template below `physical_clone_min_bytes` is restored
logically. Its table definitions, and which of its tables hold rows,
are read once per template and prepare; each clone then runs its
`CREATE TABLE`s as one batch and copies only the tables that hold
rows. A clone that does not exist yet is built in place. One that does
has its tables moved into a private `_tmrs_…_o` schema in one
`RENAME TABLE` first, so the database never stops existing; that schema
is dropped in the background. Each restore writes its stage ahead to
the store, so a stage a crashed restore or a failed drop leaves behind
is dropped by exact name at the next daemon start or GC sweep (see
[crash leftovers](#crash-leftovers)). `treeman doctor` reports
the template, durable and restore-stage schemas on each MySQL server,
with their table count and size on disk.

### Retention / GC

A periodic daemon sweep (every `snapshots.gc_interval_minutes`, default
60) evicts cached templates that exceed any of the retention knobs, then
drops the engine-side template DB + its SQLite row. Each eviction emits
an event so you can see what went and why:

| Knob | Default | Evicts when… | Event |
|---|---|---|---|
| `snapshots.cap_per_repo` | 8 | a repo has more than N cached templates (LRU) | `snapshots:evict:cap` |
| `snapshots.keep_per_source` | 500 | a single source DB has more than N templates | `snapshots:evict:source` |
| `snapshots.max_age_days` | 30 | a template is older than N days | `snapshots:evict:age` |
| `snapshots.max_total_gb` | 50 | total cached size exceeds N GB (largest-first) | `snapshots:evict:size` |

The same sweep retries the database teardown of deleted worktrees whose
earlier teardown failed (`db:teardown:retry`), and drops branch_scoped
durables that have gone unused for `durables.max_age_days` (default 30;
negative keeps them forever) even though their branch still exists
(`branch:reap`, reason `expired`). The durable a worktree's active
namespace currently mirrors is never dropped.

Eviction also runs inline right after a new template is recorded (the
`cap_per_repo` check), so disk stays bounded without waiting for the
sweep. See the full event list in [events.md](events.md).

### Crash leftovers

Before treeman creates a template or captures a branch_scoped durable,
it writes the name it is about to create into the SQLite store, and it
clears that record in the same transaction that records the template
or durable. A record that outlives its create names exactly what a
crash may have stranded, so nothing has to list the engine's databases
to find it:

- A create is still running, never stranded, while its record is
  younger than 15 minutes (the stall timeout a build's lease runs on)
  or while the process that started it still holds its lock in the
  store's `locks/` directory. The lock dies with that process, so a
  build that runs longer than 15 minutes stays protected and a crashed
  one is released the moment it dies.
- `treeman doctor` probes each pending template that is not still
  running by its exact name (and its `_spare1`..`_spare16` slots) and
  reports the ones that exist as ORPHAN templates; `treeman doctor
  --fix` drops them and clears the records. Spares are always probed by
  exact slot name, never by prefix, whether they are counted, reaped or
  evicted.
- The daemon drops a durable whose capture is pending but no longer
  running and clears the record (`branch:reap`, reason
  `orphan_untracked`).
- The daemon drops the schemas of a MySQL restore stage whose restore
  is no longer running and whose background drop never finished,
  probing each configured server by the stage's exact names, at start
  and on every GC sweep.

Templates, durables and restore stages stranded before treeman wrote
these records have no record to look up. `treeman doctor --fix
--legacy-sweep` (MCP: `doctor fix=true legacy_sweep=true`) finds them by
listing every `_tm_` / `tm_` / `_tm:` template, `_tmbs_` / `tmbs_` /
`tmbs-` durable and `_tmrs_` MySQL restore-stage namespace on each
configured engine once, then drops the ones no snapshot row, durable
row or pending create names (`branch:reap`, reason `legacy_untracked`;
a restore stage only once it is a day old). That listing reads every database on the
server, so it runs only when you ask for it; no routine path does it.
A pending create is left to the exact-name probe above, so the sweep
never drops a build that is still running.

## Frameworks

`treeman frameworks detect` lists every framework treeman recognises in the
current repo, and you can declare your own under the `frameworks:`
config block. The full built-in preset table — markers, migration
directories, and engine hint per framework — is generated from the
detector registry: **[frameworks.md](frameworks.md)**.

All migration files, lockfiles, and dumps are content-hashed (BLAKE3);
there is no per-framework "hash mode" (the legacy filename/checksum
distinction is gone — it relied on an append-only convention that
wasn't enforced, so an in-place edit could keep a stale template
alive). Per-directory hashes are cached against the dir's `(mtime, file
count)` so an unchanged tree skips the re-read; any content, add, or
remove moves the fingerprint and triggers a rebuild.
