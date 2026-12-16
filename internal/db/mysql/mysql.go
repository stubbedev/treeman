// Package mysql is the treeman MySQL driver. database/sql +
// go-sql-driver/mysql uses MySQL's text protocol by default so DDL
// like USE / SHOW CREATE TABLE / SET SESSION just works — avoiding
// the 1295 "not supported in prepared statement protocol" error
// these statements trigger when issued via the prepared-statement
// protocol.
package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/adapter"
	"github.com/stubbedev/treeman/internal/db/containerip"
	"github.com/stubbedev/treeman/internal/db/ident"
	"github.com/stubbedev/treeman/internal/db/reachability"
	"github.com/stubbedev/treeman/internal/db/restorestage"
	"github.com/stubbedev/treeman/internal/migrations/framework"
)

// Driver wraps a *sql.DB plus the connection config used to open it.
type Driver struct {
	DB  *sql.DB
	cfg config.MysqlConn

	// strategyMu guards lastCloneStrategy. Callers query via
	// LastCloneStrategy after a SnapshotCreate to learn which path
	// (physical / logical) actually ran for observability.
	strategyMu        sync.Mutex
	lastCloneStrategy CloneStrategy

	// stagesMu guards stages. Keyed by template name, each entry holds
	// a sharedOnce that exports the (immutable) template's InnoDB
	// tablespaces to a staging dir once. SnapshotRestoreStaged then
	// imports from staging without re-taking FLUSH TABLES … FOR EXPORT
	// on the shared template, so a fan-out of N restores no longer
	// serializes on that per-template export lock. See physical_stage.go.
	stagesMu sync.Mutex
	stages   map[string]*sharedOnce[*stagedTemplate]

	// strategyCache memoizes chooseStrategy per database — the size
	// probe (information_schema SUM) returns the same answer for every
	// clone in one fan-out wave, so the Nth call shouldn't re-query it.
	strategyCacheMu sync.Mutex
	strategyCache   map[string]CloneStrategy

	plansMu sync.Mutex
	plans   map[string]*sharedOnce[clonePlan]

	// physicalMinBytes carries the database's configured
	// `physical_clone_min_bytes` override (nil = package default).
	// Written once by SetPhysicalCloneMinBytes immediately after
	// Connect, before the driver is shared with any goroutine.
	physicalMinBytes *int64

	// envPhysicalMinBytes carries the threshold parsed from
	// physicalMinBytesEnv by Connect (nil = unset). It wins over
	// physicalMinBytes.
	envPhysicalMinBytes *int64

	// drops runs the DROP DATABASE of each finished restore's stage
	// off the restore's critical path, on a pool of its own that
	// outlives DB. See background_drops.go.
	drops *backgroundDrops

	stageLedger restorestage.Ledger
}

func (d *Driver) RecordStagesIn(ledger restorestage.Ledger) {
	d.stageLedger = ledger
}

// GateBackgroundDrops makes every background stage drop wait for gate
// before it runs, so the drops share a budget with the restores that
// produce them. Call it immediately after Connect, before the driver
// restores anything or is shared with any goroutine.
func (d *Driver) GateBackgroundDrops(gate DropGate) {
	d.drops.gate = gate
}

// LastCloneStrategy returns the CloneStrategy used by the most recent
// SnapshotCreate call on this driver. "" before any call. Used by the
// prepare layer to emit a snapshot_clone_strategy event so users can
// see whether the fast physical path or the logical fallback ran.
func (d *Driver) LastCloneStrategy() CloneStrategy {
	d.strategyMu.Lock()
	defer d.strategyMu.Unlock()
	return d.lastCloneStrategy
}

// setLastStrategy is the writer side of LastCloneStrategy. Called from
// SnapshotCreate's dispatcher under strategyMu.
func (d *Driver) setLastStrategy(s CloneStrategy) {
	d.strategyMu.Lock()
	d.lastCloneStrategy = s
	d.strategyMu.Unlock()
}

// Connect opens a pooled mysql connection at the server level (no
// default DB scope so DDL like CREATE/DROP DATABASE works). Three
// connection modes are auto-detected from cfg:
//
//   - Container/ComposeService set → containerip rewrites Host:Port
//     to the published mapping (or bridge-network IP fallback), then
//     dials TCP.
//   - cfg.Host starts with "/" → unix-socket DSN
//     (`unix(/var/run/mysqld/mysqld.sock)`), TCP probe skipped.
//   - Otherwise → plain TCP. Probe runs first so unreachable
//     services surface a clean error before sqlx-style noise.
//
// An unparseable or negative TREEMAN_MYSQL_PHYSICAL_MIN_BYTES fails
// Connect before any dial, so a typo never silently picks a different
// clone strategy than the one asked for.
func Connect(ctx context.Context, cfg config.MysqlConn) (*Driver, error) {
	envMinBytes, err := physicalCloneMinBytesFromEnv()
	if err != nil {
		return nil, err
	}
	if cfg.Port == 0 {
		cfg.Port = 3306
	}
	if strings.HasPrefix(cfg.Host, "/") {
		return adapter.Await(ctx, func(ctx context.Context) (*Driver, error) {
			return dial(ctx, cfg, cfg.Host, envMinBytes)
		})
	}
	return adapter.Connect(ctx, "mysql", containerip.FromRef(cfg.ContainerRef, cfg.Port), cfg.Host, cfg.Port,
		func(ctx context.Context, host string, port uint16) (*Driver, error) {
			c := cfg
			c.Host, c.Port = host, port
			return dial(ctx, c, net.JoinHostPort(host, strconv.Itoa(int(port))), envMinBytes)
		})
}

// dial opens a pool against cfg and completes one handshake. A
// handshake the server never got to answer (the connection refused,
// reset or closed) is an engine-unreachable failure at addr.
// envMinBytes is the already-validated physicalMinBytesEnv override.
func dial(ctx context.Context, cfg config.MysqlConn, addr string, envMinBytes *int64) (*Driver, error) {
	dsn, err := connDSN(cfg)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	adapter.ConfigurePool(db, int(cfg.PoolMax))
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping mysql: %w",
			reachability.HandshakeError(ctx, "mysql", addr, err, gomysql.ErrInvalidConn, driver.ErrBadConn))
	}
	dropDB, err := sql.Open("mysql", dsn)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open the mysql background drop pool: %w", err)
	}
	adapter.ConfigurePool(dropDB, backgroundDropLimit)
	return &Driver{
		DB:                  db,
		cfg:                 cfg,
		drops:               newBackgroundDrops(backgroundDropLimit, dropDB),
		envPhysicalMinBytes: envMinBytes,
	}, nil
}

// connDSN renders cfg as a go-sql-driver DSN: a unix socket when Host
// is a path, TCP otherwise. The driver reads the user and password of a
// DSN verbatim, so they go in unescaped; URL-escaping them sent
// `p%28w` for a `p(w` password and failed authentication.
func connDSN(cfg config.MysqlConn) (string, error) {
	mc := gomysql.NewConfig()
	mc.User = cfg.User
	mc.Passwd = cfg.Password
	mc.ParseTime = true
	mc.MultiStatements = true
	if err := mc.Apply(gomysql.Charset("utf8mb4", "")); err != nil {
		return "", fmt.Errorf("mysql dsn for %s@%s: %w", cfg.User, cfg.Host, err)
	}
	if strings.HasPrefix(cfg.Host, "/") {
		mc.Net, mc.Addr = "unix", cfg.Host
	} else {
		mc.Net, mc.Addr = "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
	}
	return mc.FormatDSN(), nil
}

// Endpoint is the host and port the driver dials: the configured
// address after container resolution, or the unix socket path.
func (d *Driver) Endpoint() (host string, port uint16) { return d.cfg.Host, d.cfg.Port }

// CloseDetached removes the staging dirs and closes the pool without
// waiting for the restore stages still being dropped in the
// background: those keep their own pool until the returned drain runs.
// The caller owns the drain and must run it.
func (d *Driver) CloseDetached() (DrainFunc, error) {
	drain := d.drops.detach()
	d.removeStages()
	return drain, d.DB.Close()
}

// CloseAndDrain closes the driver and waits for its background stage
// drops, cancelling them once timeout passes.
func (d *Driver) CloseAndDrain(timeout time.Duration) error {
	drain, err := d.CloseDetached()
	drain(timeout)
	return err
}

// Close closes the driver and waits for its background stage drops,
// at most DropDrainTimeout.
func (d *Driver) Close() error {
	return d.CloseAndDrain(DropDrainTimeout)
}

// EngineVersion → `SELECT VERSION()`.
func (d *Driver) EngineVersion(ctx context.Context) (string, error) {
	var v string
	row := d.DB.QueryRowContext(ctx, "SELECT VERSION()")
	if err := row.Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

// MaxConnections returns the server's @@max_connections setting.
// Used by the fanout auto-tuner to compute a safe outer-concurrency
// cap from the connection budget. Returns 0 + error on probe failure
// so callers can fall back to a conservative hardcoded default.
func (d *Driver) MaxConnections(ctx context.Context) (int, error) {
	var v int
	if err := d.DB.QueryRowContext(ctx, "SELECT @@max_connections").Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}

// createCharsetClause returns the DEFAULT CHARACTER SET / COLLATE
// suffix for CREATE DATABASE statements: the connection's configured
// charset + collation, or the long-standing utf8mb4 /
// utf8mb4_unicode_ci defaults when omitted — omitted fields must keep
// provisioning byte-identical databases to existing setups.
// charset/collation are restricted to identifier characters by config
// validation, so concatenation here is injection-safe.
func (d *Driver) createCharsetClause() string {
	charset, collation := "utf8mb4", "utf8mb4_unicode_ci"
	if d.cfg.Charset != "" {
		charset = d.cfg.Charset
	}
	if d.cfg.Collation != "" {
		collation = d.cfg.Collation
	}
	return " DEFAULT CHARACTER SET " + charset + " COLLATE " + collation
}

// EnsureDB idempotently creates `name` with the connection's charset
// and collation (utf8mb4 / unicode_ci unless configured).
func (d *Driver) EnsureDB(ctx context.Context, name string) error {
	qname, err := ident.QuoteMySQL(name)
	if err != nil {
		return err
	}
	//nolint:gosec // qname is validated/quoted via ident.QuoteMySQL; charset/collation via config validation
	stmt := "CREATE DATABASE IF NOT EXISTS " + qname + d.createCharsetClause()
	if _, err := d.DB.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("CREATE DATABASE %s: %w", qname, err)
	}
	return nil
}

// DropMatching drops every database whose name starts with prefix.
// Returns the names that were actually dropped.
//
// DROPs run in parallel because each `wt delete` typically fans out
// across source + template + N paratest clones (1+1+8 = 10 databases on
// a default setup), and DROP DATABASE serializes only on the
// pg_database-equivalent lock — independent names don't contend. The cap
// (16) covers the whole default fan-out in one wave while still bounding
// concurrency on a pathologically large match set.
func (d *Driver) DropMatching(ctx context.Context, prefix string) ([]string, error) {
	matched, err := d.ListMatching(ctx, prefix)
	if err != nil {
		return nil, err
	}
	g, gctx := errgroup.WithContext(ctx)
	limit := 16
	if limit > len(matched) && len(matched) > 0 {
		limit = len(matched)
	}
	if limit < 1 {
		limit = 1
	}
	g.SetLimit(limit)
	for _, n := range matched {
		g.Go(func() error {
			qn, err := ident.QuoteMySQL(n)
			if err != nil {
				return err
			}
			if _, err := d.DB.ExecContext(gctx, "DROP DATABASE IF EXISTS "+qn); err != nil {
				return fmt.Errorf("DROP DATABASE %s: %w", qn, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return matched, nil
}

// ListMatching returns every database whose name starts with prefix.
// CONVERT … USING utf8mb4 guards against the MySQL 8 VARBINARY-on-
// charset-mismatch decode failure that information_schema otherwise
// returns when the server and client default charsets disagree.
func (d *Driver) ListMatching(ctx context.Context, prefix string) ([]string, error) {
	like := strings.ReplaceAll(prefix, "_", `\_`) + "%"
	rows, err := d.DB.QueryContext(ctx,
		`SELECT CONVERT(SCHEMA_NAME USING utf8mb4) AS SCHEMA_NAME
		 FROM information_schema.SCHEMATA
		 WHERE SCHEMA_NAME LIKE ?`, like)
	if err != nil {
		return nil, fmt.Errorf("list mysql databases: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (d *Driver) ExistingDatabases(ctx context.Context, names []string) ([]string, error) {
	return d.namesFoundIn(ctx, "information_schema.SCHEMATA", "SCHEMA_NAME", names)
}

func (d *Driver) namesFoundIn(ctx context.Context, view, column string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	query, args := exactNameProbes(view, column, names)
	rows, err := d.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("probe %s.%s for %v: %w", view, column, names, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("probe %s.%s for %v: %w", view, column, names, err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("probe %s.%s for %v: %w", view, column, names, err)
	}
	return out, nil
}

func exactNameProbes(view, column string, names []string) (string, []any) {
	probe := "SELECT ? FROM DUAL WHERE EXISTS(SELECT 1 FROM " + view + " WHERE " + column + " = ?)"
	branches := make([]string, len(names))
	args := make([]any, 0, 2*len(names))
	for i, n := range names {
		branches[i] = probe
		args = append(args, n, n)
	}
	return strings.Join(branches, " UNION ALL "), args
}

// DatabaseExists returns true iff `name` is present in
// information_schema.SCHEMATA. Cheaper than ListMatching for an
// exact-name lookup.
func (d *Driver) DatabaseExists(ctx context.Context, name string) (bool, error) {
	row := d.DB.QueryRowContext(ctx,
		`SELECT 1 FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?`, name)
	var one int
	err := row.Scan(&one)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// AppliedBatches reads t from database db: the batch of every migration
// it records, keyed by name. found is false when db has no such table
// with both columns.
func (d *Driver) AppliedBatches(ctx context.Context, db string, t framework.BatchTable) (map[string]int, bool, error) {
	qdb, err := ident.QuoteMySQL(db)
	if err != nil {
		return nil, false, err
	}
	qt, err := ident.QuoteMySQL(t.Table)
	if err != nil {
		return nil, false, err
	}
	qn, err := ident.QuoteMySQL(t.NameColumn)
	if err != nil {
		return nil, false, err
	}
	qb, err := ident.QuoteMySQL(t.BatchColumn)
	if err != nil {
		return nil, false, err
	}
	batches, found, err := adapter.AppliedBatches(ctx, d.DB,
		`SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME IN (?, ?)`,
		[]any{db, t.Table, t.NameColumn, t.BatchColumn},
		"SELECT "+qn+", "+qb+" FROM "+qdb+"."+qt)
	if err != nil {
		return nil, false, fmt.Errorf("mysql %s.%s: %w", db, t.Table, err)
	}
	return batches, found, nil
}

// FlushDatabase drops + recreates `name`, leaving it empty.
func (d *Driver) FlushDatabase(ctx context.Context, name string) error {
	if _, err := d.DropMatching(ctx, name); err != nil {
		return err
	}
	return d.EnsureDB(ctx, name)
}

// SnapshotCreate clones `source` into `template`: base tables and
// their data via cloneTables, then the dictionary-only objects (views,
// triggers) via cloneDictionaryObjects.
func (d *Driver) SnapshotCreate(ctx context.Context, source, template string) error {
	d.forgetPlan(template)
	if err := d.cloneTables(ctx, source, template); err != nil {
		return err
	}
	return d.cloneDictionaryObjects(ctx, source, template)
}

// cloneTables recreates `dest` holding `source`'s base tables and data,
// using the fastest available strategy:
//
//  1. PHYSICAL: InnoDB transferable tablespaces. Requires
//     `connections.mysql.container` / `compose_service` to be set so
//     treeman can `<container-engine> exec cp` the .ibd / .cfg files
//     inside the container (preserving the mysql:mysql ownership the
//     server needs to IMPORT them). Several times faster than the
//     logical path on non-trivial schemas because it skips the
//     INSERT ... SELECT round-trips entirely. See physical_clone.go.
//
//  2. LOGICAL: the serial-DDL + parallel-INSERT-SELECT loader (see
//     logicalCloneTables). Always available; picked when the
//     physical preconditions aren't met OR when physical was
//     attempted but failed (the warning is logged and the fall-back
//     takes over).
//
// The strategy chosen for this call is recorded on the Driver and
// retrievable via LastCloneStrategy(); the prepare layer reads it to
// emit a snapshot_clone_strategy event. Views and triggers are not
// copied; callers replay them with cloneDictionaryObjects.
func (d *Driver) cloneTables(ctx context.Context, source, dest string) error {
	strategy, err := d.chooseStrategy(ctx, source)
	if err != nil {
		return fmt.Errorf("clone %s into %s: %w", source, dest, err)
	}
	if strategy == CloneStrategyLogical {
		d.setLastStrategy(CloneStrategyLogical)
		return d.logicalCloneTables(ctx, source, dest)
	}
	ok, perr := d.tryPhysicalSnapshotCreate(ctx, source, dest)
	if ok {
		d.setLastStrategy(CloneStrategyPhysical)
		return nil
	}
	if skip, isSkip := errors.AsType[*physicalSkippedError](perr); isSkip {
		slog.Debug("mysql physical clone preconditions not met; using logical fallback",
			"source", source, "dest", dest, "reason", skip.reason)
	} else if perr != nil {
		slog.Warn("mysql physical clone failed; falling back to logical clone",
			"source", source, "dest", dest, "error", perr)
	}
	d.setLastStrategy(CloneStrategyLogical)
	return d.logicalCloneTables(ctx, source, dest)
}

// defaultPhysicalCloneMinBytes is the source-size floor at/above which
// the clone path switches from the logical INSERT…SELECT loader to
// InnoDB transferable tablespaces. Below it logical is faster: physical
// pays a fixed per-table FLUSH/copy/IMPORT cost that dominates for the
// common many-small-tables schema, while logical scales with row volume
// (cheap when tables are small). 1 GiB is deliberately conservative.
const defaultPhysicalCloneMinBytes int64 = 1 << 30

// physicalMinBytesEnv names the env var that overrides the
// physical-clone threshold of every database (e2e tests force the
// physical path through it).
const physicalMinBytesEnv = "TREEMAN_MYSQL_PHYSICAL_MIN_BYTES"

// physicalCloneMinBytesFromEnv parses physicalMinBytesEnv: nil when
// unset or empty, an error naming the variable and its value when it
// is not a non-negative base-10 integer.
func physicalCloneMinBytesFromEnv() (*int64, error) {
	v := os.Getenv(physicalMinBytesEnv)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s=%q: want a non-negative integer byte count: %w", physicalMinBytesEnv, v, err)
	}
	if n < 0 {
		return nil, fmt.Errorf("%s=%q: want a non-negative integer byte count", physicalMinBytesEnv, v)
	}
	return &n, nil
}

// physicalCloneMinBytes resolves the threshold: the
// physicalMinBytesEnv override parsed by Connect wins over the
// database's configured `physical_clone_min_bytes`, which wins over
// the package default.
func (d *Driver) physicalCloneMinBytes() int64 {
	if d.envPhysicalMinBytes != nil {
		return *d.envPhysicalMinBytes
	}
	if d.physicalMinBytes != nil {
		return *d.physicalMinBytes
	}
	return defaultPhysicalCloneMinBytes
}

// SetPhysicalCloneMinBytes installs the database's configured
// `physical_clone_min_bytes` threshold; nil leaves the default in
// place. Call right after Connect, before the driver reaches any
// SnapshotCreate.
func (d *Driver) SetPhysicalCloneMinBytes(n *int64) {
	d.physicalMinBytes = n
}

// PreferLogicalFor reports whether the auto strategy selector picks
// logical for `db`. The prepare layer reads this to decide whether the
// cold-build path can fan source → [template + clones] in one parallel
// wave (logical clones don't share a per-source FLUSH lock); the
// physical path keeps its 2-step snapshot-create + staged-restore flow
// where the staging dir absorbs the lock contention.
func (d *Driver) PreferLogicalFor(ctx context.Context, db string) (bool, error) {
	s, err := d.chooseStrategy(ctx, db)
	if err != nil {
		return false, err
	}
	return s == CloneStrategyLogical, nil
}

// chooseStrategy picks the optimal clone strategy for `db` by source
// size: physical only once the data is large enough to amortize its
// per-table overhead, logical otherwise. The size floor comes from
// physicalCloneMinBytes. A size-probe error is returned and nothing is
// memoized, so a transient failure never pins a large database to the
// slow path. Memoized per db on the driver otherwise: fan-out waves ask
// the same question N times.
func (d *Driver) chooseStrategy(ctx context.Context, db string) (CloneStrategy, error) {
	d.strategyCacheMu.Lock()
	if s, ok := d.strategyCache[db]; ok {
		d.strategyCacheMu.Unlock()
		return s, nil
	}
	d.strategyCacheMu.Unlock()

	bytes, err := d.sourceDataBytes(ctx, db)
	if err != nil {
		return "", fmt.Errorf("choose clone strategy for %s: probe source size: %w", db, err)
	}
	s := CloneStrategyLogical
	if bytes >= d.physicalCloneMinBytes() {
		s = CloneStrategyPhysical
	}

	d.strategyCacheMu.Lock()
	if d.strategyCache == nil {
		d.strategyCache = map[string]CloneStrategy{}
	}
	d.strategyCache[db] = s
	d.strategyCacheMu.Unlock()
	return s, nil
}

// sourceDataBytes returns the on-disk size (data + index length) of
// every table in `db`, summed. Used by the auto strategy selector.
func (d *Driver) sourceDataBytes(ctx context.Context, db string) (int64, error) {
	var n sql.NullInt64
	err := d.DB.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(DATA_LENGTH + INDEX_LENGTH), 0)
		 FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?`, db).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n.Int64, nil
}

// logicalCloneTables is the always-available clone path: it recreates
// `dest` and fills it from `source` following a clonePlan, so the DDL
// runs as one batch and only tables holding rows are copied.
func (d *Driver) logicalCloneTables(ctx context.Context, source, dest string) error {
	qdest, err := ident.QuoteMySQL(dest)
	if err != nil {
		return err
	}
	plan, err := d.planClone(ctx, source)
	if err != nil {
		return err
	}
	if _, err := d.DB.ExecContext(ctx, "DROP DATABASE IF EXISTS "+qdest); err != nil {
		return err
	}
	if _, err := d.DB.ExecContext(ctx, "CREATE DATABASE "+qdest+d.createCharsetClause()); err != nil {
		return err
	}
	return d.buildFromPlan(ctx, plan, source, dest)
}

// schemaObject is one base table or view enumerated from
// information_schema for the clone. kind is the raw TABLE_TYPE.
type schemaObject struct{ name, kind string }

// listTablesAndViews enumerates the base tables and views in `source`,
// splitting them into separate slices so SnapshotCreate can run the
// table DDL/data passes before replaying views (which may depend on
// tables or other views).
func (d *Driver) listTablesAndViews(ctx context.Context, source string) (tables, views []schemaObject, err error) {
	rows, err := d.DB.QueryContext(ctx, `
		SELECT
			CONVERT(TABLE_NAME USING utf8mb4) AS TABLE_NAME,
			CONVERT(TABLE_TYPE USING utf8mb4) AS TABLE_TYPE
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME
	`, source)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var n, k string
		if err := rows.Scan(&n, &k); err != nil {
			return nil, nil, err
		}
		row := schemaObject{name: n, kind: k}
		if k == "VIEW" {
			views = append(views, row)
		} else {
			tables = append(tables, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return tables, views, nil
}

// cloneDictionaryObjects replays the schema objects that live only in
// the server's data dictionary — views, then triggers — from source
// onto template. No clone path carries them implicitly: the logical
// path copies CREATE TABLE + INSERT…SELECT and the physical paths copy
// base-table .ibd files, so it runs after every successful clone, on
// all three paths.
func (d *Driver) cloneDictionaryObjects(ctx context.Context, source, template string) error {
	if err := d.cloneViews(ctx, source, template); err != nil {
		return err
	}
	return d.cloneTriggers(ctx, source, template)
}

// cloneViews replays every view from source into template on a single
// connection. SHOW CREATE VIEW runs with source as the current
// database, as mysqldump does: MySQL then prints the view's own name
// and its same-schema references unqualified, so the DDL lands in
// template and reads template's tables. Asked from elsewhere it
// qualifies both with source, which re-creates the view in source
// (ERROR 1050) or, worse, points the clone at source's data. Each
// view runs under the client charset and collation it was defined
// with. Views that read a view not created yet are retried in a later
// pass, so definition order doesn't matter.
func (d *Driver) cloneViews(ctx context.Context, source, template string) error {
	_, views, err := d.listTablesAndViews(ctx, source)
	if err != nil || len(views) == 0 {
		return err
	}
	qsource, err := ident.QuoteMySQL(source)
	if err != nil {
		return err
	}
	qtemplate, err := ident.QuoteMySQL(template)
	if err != nil {
		return err
	}
	conn, releaseConn, err := sessionConn(ctx, d.DB)
	if err != nil {
		return err
	}
	defer releaseConn()
	if err := applyCloneSession(ctx, conn); err != nil {
		return err
	}
	defs := make([]viewDef, 0, len(views))
	if _, err := conn.ExecContext(ctx, "USE "+qsource); err != nil {
		return fmt.Errorf("USE %s: %w", qsource, err)
	}
	for _, v := range views {
		def, err := showCreateView(ctx, conn, v.name)
		if err != nil {
			return fmt.Errorf("%s: %w", qsource, err)
		}
		defs = append(defs, def)
	}
	if _, err := conn.ExecContext(ctx, "USE "+qtemplate); err != nil {
		return fmt.Errorf("USE %s: %w", qtemplate, err)
	}
	for len(defs) > 0 {
		var pending []viewDef
		var lastErr error
		for _, def := range defs {
			if err := createView(ctx, conn, def); err != nil {
				if !isNoSuchTable(err) {
					return fmt.Errorf("recreate view %s in %s: %w", def.name, qtemplate, err)
				}
				pending, lastErr = append(pending, def), err
			}
		}
		if len(pending) == len(defs) {
			return fmt.Errorf("recreate views in %s: %d left with unresolvable dependencies: %w", qtemplate, len(pending), lastErr)
		}
		defs = pending
	}
	return nil
}

type viewDef struct{ name, create, charset, collation string }

func showCreateView(ctx context.Context, conn *sql.Conn, name string) (viewDef, error) {
	qv, err := ident.QuoteMySQL(name)
	if err != nil {
		return viewDef{}, err
	}
	def := viewDef{name: name}
	var gotName string
	if err := conn.QueryRowContext(ctx, "SHOW CREATE VIEW "+qv).Scan(&gotName, &def.create, &def.charset, &def.collation); err != nil {
		return viewDef{}, fmt.Errorf("SHOW CREATE VIEW %s: %w", qv, err)
	}
	return def, nil
}

func createView(ctx context.Context, conn *sql.Conn, def viewDef) error {
	if _, err := conn.ExecContext(
		ctx,
		"SET SESSION character_set_client = ?, collation_connection = ?",
		def.charset,
		def.collation,
	); err != nil {
		return fmt.Errorf("set view charset %s/%s: %w", def.charset, def.collation, err)
	}
	_, err := conn.ExecContext(ctx, def.create)
	return err
}

// isNoSuchTable reports MySQL's ER_NO_SUCH_TABLE: a view's dependency
// doesn't exist yet.
func isNoSuchTable(err error) bool {
	return hasErrorNumber(err, erNoSuchTable)
}

// hasErrorNumber reports whether err wraps a MySQL server error with
// one of the given numbers.
func hasErrorNumber(err error, numbers ...uint16) bool {
	me, ok := errors.AsType[*gomysql.MySQLError](err)
	return ok && slices.Contains(numbers, me.Number)
}

// cloneTriggers replays every trigger from `source` onto `template`.
// Without this replay every clone silently loses its triggers (issue
// #20: trigger-dependent tests pass serially against the source and
// fail on the paratest worker clones — same bug class as the ES clone
// dropping aliases).
//
// Replay follows ACTION_ORDER so multi-trigger chains declared with
// FOLLOWS/PRECEDES land in the same firing order without needing the
// clause itself, and each trigger is created under its original
// sql_mode (as mysqldump does) so body semantics don't shift.
func (d *Driver) cloneTriggers(ctx context.Context, source, template string) error {
	qsource, err := ident.QuoteMySQL(source)
	if err != nil {
		return err
	}
	qtemplate, err := ident.QuoteMySQL(template)
	if err != nil {
		return err
	}
	rows, err := d.DB.QueryContext(ctx, `
		SELECT CONVERT(TRIGGER_NAME USING utf8mb4)
		FROM information_schema.TRIGGERS
		WHERE TRIGGER_SCHEMA = ?
		ORDER BY EVENT_OBJECT_TABLE, EVENT_MANIPULATION, ACTION_TIMING, ACTION_ORDER`, source)
	if err != nil {
		return fmt.Errorf("list triggers for %s: %w", qsource, err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}

	conn, releaseConn, err := sessionConn(ctx, d.DB)
	if err != nil {
		return err
	}
	defer releaseConn()
	if _, err := conn.ExecContext(ctx, "USE "+qtemplate); err != nil {
		return fmt.Errorf("USE %s: %w", qtemplate, err)
	}
	for _, name := range names {
		mode, stmt, err := showCreateTrigger(ctx, conn, qsource, name)
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode = ?", mode); err != nil {
			return fmt.Errorf("set sql_mode for trigger %s: %w", name, err)
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("recreate trigger %s on %s: %w", name, qtemplate, err)
		}
	}
	return nil
}

// showCreateTrigger returns (sql_mode, original CREATE statement) for
// qsource.name. Scans SHOW CREATE TRIGGER by column position — column 2
// is sql_mode, column 3 the statement — discarding the rest, so the
// 6-vs-7 column difference across server versions doesn't matter. The
// statement references its table unqualified, so the caller must have
// USE'd the destination database before executing it.
func showCreateTrigger(ctx context.Context, conn *sql.Conn, qsource, name string) (mode, stmt string, err error) {
	qt, err := ident.QuoteMySQL(name)
	if err != nil {
		return "", "", err
	}
	rows, err := conn.QueryContext(ctx, "SHOW CREATE TRIGGER "+qsource+"."+qt)
	if err != nil {
		return "", "", fmt.Errorf("SHOW CREATE TRIGGER %s.%s: %w", qsource, qt, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return "", "", err
	}
	if len(cols) < 3 {
		return "", "", fmt.Errorf("SHOW CREATE TRIGGER %s.%s: %d columns, want >= 3", qsource, qt, len(cols))
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", "", err
		}
		return "", "", fmt.Errorf("SHOW CREATE TRIGGER %s.%s: empty result", qsource, qt)
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return "", "", err
	}
	return rawString(vals[1]), rawString(vals[2]), nil
}

// rawString renders a Scan-into-any value (string or []byte from the
// text protocol) as a string.
func rawString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return fmt.Sprint(s)
	}
}

// mysqlCloneFanout caps how many table copies run in parallel inside
// SnapshotCreate. 6 is a pragmatic default: a connection per worker
// stays comfortably under the typical 151-conn MySQL default, and
// goes wide enough to hide round-trip latency on schemas with many
// small tables.
const mysqlCloneFanout = 6

// sessionConn pins one pooled connection for work that changes its
// session state — USE, SET SESSION (foreign_key_checks, unique_checks,
// sql_log_bin, sql_mode, client charset) or table locks. The returned
// release discards the connection rather than handing it back to the
// pool, so no later query on db inherits disabled FK checks, a skipped
// binlog or a stale default database.
func sessionConn(ctx context.Context, db *sql.DB) (*sql.Conn, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("pin mysql connection: %w", err)
	}
	release := func() {
		// ErrBadConn from Raw makes database/sql close the connection
		// instead of pooling it; the Close that follows is then a no-op.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}
	return conn, release, nil
}

// applyCloneSession enables the session flags needed to skip
// constraint enforcement and binlog overhead during the bulk copy.
// `sql_log_bin=0` is load-bearing: without it MySQL falls back to
// locking source reads for INSERT … SELECT (binlog determinism
// rules), which is the root cause of the parallel-clone deadlocks
// SnapshotCreate used to hit. The grant requirement is
// SESSION_VARIABLES_ADMIN (or SUPER on 5.7); fail loudly when the
// user doesn't have it instead of silently regressing into lock
// contention.
func applyCloneSession(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "SET SESSION foreign_key_checks=0, unique_checks=0"); err != nil {
		return fmt.Errorf("disable foreign_key_checks / unique_checks: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_log_bin=0"); err != nil {
		return fmt.Errorf("disable sql_log_bin for snapshot clone (grant SESSION_VARIABLES_ADMIN or SUPER to the snapshot user): %w", err)
	}
	var v int
	if err := conn.QueryRowContext(ctx, "SELECT @@SESSION.sql_log_bin").Scan(&v); err != nil {
		return fmt.Errorf("read back @@SESSION.sql_log_bin: %w", err)
	}
	if v != 0 {
		return fmt.Errorf(
			"SET SESSION sql_log_bin=0 was accepted but the session still reports %d; check user grants (need SESSION_VARIABLES_ADMIN or SUPER)",
			v,
		)
	}
	return nil
}

// copyOneTableData runs the data half of the clone for one table.
// The destination has already been created during SnapshotCreate's
// serial DDL pass, so this only issues the INSERT … SELECT against
// pre-existing tables — no concurrent CREATEs to contend with.
func copyOneTableData(ctx context.Context, db *sql.DB, source, template, name string, cols []string) error {
	qsource, err := ident.QuoteMySQL(source)
	if err != nil {
		return err
	}
	qtemplate, err := ident.QuoteMySQL(template)
	if err != nil {
		return err
	}
	qname, err := ident.QuoteMySQL(name)
	if err != nil {
		return err
	}
	colList, err := backtickJoin(cols)
	if err != nil {
		return err
	}
	conn, releaseConn, err := sessionConn(ctx, db)
	if err != nil {
		return err
	}
	defer releaseConn()
	if err := applyCloneSession(ctx, conn); err != nil {
		return err
	}
	//nolint:gosec // identifiers validated/quoted via ident.QuoteMySQL; no user values concatenated
	copyStmt := "INSERT INTO " + qtemplate + "." + qname + " (" + colList +
		") SELECT " + colList + " FROM " + qsource + "." + qname
	if _, err := conn.ExecContext(ctx, copyStmt); err != nil {
		return fmt.Errorf("copy data for %s: %w", qname, err)
	}
	return nil
}

// nonGeneratedColumnsBySchema lists, for every table in `schema`, the
// columns whose EXTRA does not mark them generated (STORED or
// VIRTUAL), keyed by table name. Each list is in ordinal-position
// order so the INSERT column list matches the SELECT projection
// one-to-one. One query for the whole schema replaces the former
// per-table lookup in SnapshotCreate's serial DDL pass.
func nonGeneratedColumnsBySchema(ctx context.Context, conn *sql.Conn, schema string) (map[string][]string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT CONVERT(TABLE_NAME USING utf8mb4), CONVERT(COLUMN_NAME USING utf8mb4)
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ?
		  AND EXTRA NOT LIKE '%GENERATED%'
		ORDER BY TABLE_NAME, ORDINAL_POSITION`, schema)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanColumnsByTable(rows)
}

// scanColumnsByTable groups a (table_name, column_name) result set
// into a per-table column slice, preserving the row order so each
// table's list keeps the source's ordinal-position ordering (the
// query's ORDER BY guarantees that order). Split out from the query so
// the grouping is unit-testable without a live MySQL.
func scanColumnsByTable(rows *sql.Rows) (map[string][]string, error) {
	out := map[string][]string{}
	for rows.Next() {
		var tbl, col string
		if err := rows.Scan(&tbl, &col); err != nil {
			return nil, err
		}
		out[tbl] = append(out[tbl], col)
	}
	return out, rows.Err()
}

func backtickJoin(cols []string) (string, error) {
	var b strings.Builder
	for i, c := range cols {
		if err := ident.ValidateMySQL(c); err != nil {
			return "", err
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('`')
		b.WriteString(c)
		b.WriteByte('`')
	}
	return b.String(), nil
}

// SnapshotRestore replaces `target` with a clone of `template` made by
// a single direct clone (cloneTables). Symmetric to SnapshotCreate. Use
// this for one-shot restores (incremental ancestor→source); for
// restoring one template into many targets use SnapshotRestoreStaged,
// which amortizes the export across the fan-out. The clone is built in
// a private schema and swapped in by restoreViaSwap, so `target` never
// stops existing.
func (d *Driver) SnapshotRestore(ctx context.Context, template, target string) error {
	strategy, err := d.chooseStrategy(ctx, template)
	if err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	if strategy == CloneStrategyLogical {
		d.setLastStrategy(CloneStrategyLogical)
		plan, err := d.planClone(ctx, template)
		if err != nil {
			return fmt.Errorf("restore %s into %s: %w", template, target, err)
		}
		return d.restoreFromPlan(ctx, plan, template, target)
	}
	return d.restoreViaSwap(ctx, template, target, d.cloneTables)
}

// SnapshotRestoreStaged replaces `target` with a clone of `template`,
// importing from a once-per-template export instead of cloning the
// template directly (stagedCloneTables), then swapping the result in
// with restoreViaSwap like SnapshotRestore.
func (d *Driver) SnapshotRestoreStaged(ctx context.Context, template, target string) error {
	strategy, err := d.chooseStrategy(ctx, template)
	if err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	if strategy == CloneStrategyLogical {
		d.setLastStrategy(CloneStrategyLogical)
		plan, err := d.templatePlan(ctx, template)
		if err != nil {
			return fmt.Errorf("restore %s into %s: %w", template, target, err)
		}
		return d.restoreFromPlan(ctx, plan, template, target)
	}
	return d.restoreViaSwap(ctx, template, target, d.stagedCloneTables)
}

// stagedCloneTables is the fan-out clone path: one prepare clones a
// single immutable template into N targets concurrently, and the direct
// physical clone (cloneTables) takes FLUSH TABLES <template>.* FOR
// EXPORT on the shared template and holds it across the .ibd copy — so
// N concurrent direct clones serialize on that one export lock.
//
// Staging exports the template's tablespaces to a staging dir exactly
// once (ensureStage / stageTemplate, shared per template through a
// sharedOnce); every clone then imports plain file copies from staging
// (physicalRestoreFromStage) and takes no lock on the template, so the
// fan-out is bounded by disk + IMPORT rather than a serial export lock.
//
// Staging trades one extra file copy (template→staging) for that
// parallelism, so it only pays off when the same template is restored
// more than once — hence single restores use SnapshotRestore instead.
//
// Fallback chain matches the direct path: when staging is unavailable
// (no ContainerRef, engine binary absent, empty secure_file_priv,
// non-InnoDB tables, …) or fails, the clone falls back to the always-
// available logical clone. logicalCloneTables is called directly so
// no redundant FLUSH-FOR-EXPORT probe runs per clone.
func (d *Driver) stagedCloneTables(ctx context.Context, template, dest string) error {
	st, err := d.ensureStage(ctx, template)
	skip, skipped := errors.AsType[*physicalSkippedError](err)
	switch {
	case err != nil && ctx.Err() != nil:
		return fmt.Errorf("stage the tablespaces of %s: %w", template, err)
	case skipped:
		slog.Debug("mysql physical staging unavailable; using logical restore",
			"template", template, "reason", skip.reason)
	case err != nil:
		slog.Warn("mysql physical staging failed; using logical restore",
			"template", template, "error", err)
	default:
		rerr := d.physicalRestoreFromStage(ctx, st, dest)
		if rerr == nil {
			d.setLastStrategy(CloneStrategyPhysical)
			return nil
		}
		slog.Warn("mysql physical restore-from-stage failed; using logical restore",
			"template", template, "dest", dest, "error", rerr)
	}
	d.setLastStrategy(CloneStrategyLogical)
	return d.logicalCloneTables(ctx, template, dest)
}

// DropSnapshot drops a template DB. Idempotent. Also reaps any staging
// dir holding that template's exported tablespaces (best-effort — a
// fresh daemon that never staged this template still resolves the path
// from secure_file_priv, so eviction across process restarts is clean).
func (d *Driver) DropSnapshot(ctx context.Context, template string) error {
	qtemplate, err := ident.QuoteMySQL(template)
	if err != nil {
		return err
	}
	d.forgetPlan(template)
	_, err = d.DB.ExecContext(ctx, "DROP DATABASE IF EXISTS "+qtemplate)
	return errors.Join(err, d.dropStage(ctx, template))
}

// DropDatabase drops EXACTLY the named database — never a prefix match.
// Unlike DropMatching (which is `LIKE 'name%'` and used to reap a
// worktree's whole clone family), this touches only the single name
// given. branch_scoped teardown/reset/empty must use it: the active
// namespace there is often a bare app DB name (e.g. `kontainer`) that
// is a prefix of every linked worktree's `kontainer_<slug>`, so a
// prefix drop would wipe sibling worktrees' databases. Idempotent.
func (d *Driver) DropDatabase(ctx context.Context, name string) error {
	qn, err := ident.QuoteMySQL(name)
	if err != nil {
		return err
	}
	d.forgetPlan(name)
	_, err = d.DB.ExecContext(ctx, "DROP DATABASE IF EXISTS "+qn)
	return err
}
