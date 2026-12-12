package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/stubbedev/treeman/internal/engine"
)

// FileHash is one entry in an InputVector: the relpath of a file under
// an input glob plus its content hash. Ordered by Path within a vector
// so prefix comparisons are well-defined.
type FileHash struct {
	Path string `json:"path"`
	Hash string `json:"hash"`
}

// InputVector is the ordered per-input file list (path + content hash)
// captured at snapshot time. Used by FindAncestorSnapshot to detect a
// cached template whose vectors are prefixes of the current run's —
// the building block for incremental cold builds.
type InputVector []FileHash

// SnapshotRecord mirrors a row in the `snapshots` table.
type SnapshotRecord struct {
	Fingerprint    string
	Engine         string
	EngineVersion  string
	SourceDB       string
	TemplateName   string
	MigrationsHash string
	DumpHash       string
	LockfileHashes map[string]string
	// Connection is the `databases[].connection` selector the template
	// was built through (empty = the singular connections.<family>
	// block). GC routes the engine-side drop at that server (#44).
	Connection string
	// Inputs is the per-input ordered file vector captured at build
	// time. Keys are input globs (matching the keys used in
	// LockfileHashes). Empty for snapshots predating the inputs_json
	// column (those can't participate as ancestors).
	Inputs map[string]InputVector
	// Ledger records which migrate run applied each input file; nil
	// when unknown. Not part of the JSON views of a snapshot.
	Ledger     *AppliedLedger `json:"-"`
	SizeBytes  int64
	CreatedAt  int64
	LastUsedAt int64
	UseCount   int64
	RepoID     int64
}

// LookupSnapshot returns the snapshot row for `fingerprint`, or
// (nil, nil) if no row exists. Errors only on DB faults.
func (s *Store) LookupSnapshot(ctx context.Context, fingerprint string) (*SnapshotRecord, error) {
	row := s.DB.QueryRowContext(ctx, `
		SELECT fingerprint, engine, engine_version, source_db, template_name,
		       migrations_hash, COALESCE(dump_hash,''), COALESCE(lockfile_hashes_json,'{}'),
		       COALESCE(inputs_json,'{}'), ledger_json, connection, COALESCE(repo_id,0),
		       COALESCE(size_bytes,0), created_at, last_used_at, use_count
		FROM snapshots WHERE fingerprint = ?`, fingerprint)
	var r SnapshotRecord
	var enc snapshotJSON
	err := row.Scan(&r.Fingerprint, &r.Engine, &r.EngineVersion, &r.SourceDB,
		&r.TemplateName, &r.MigrationsHash, &r.DumpHash, &enc.lockfiles, &enc.inputs, &enc.ledger,
		&r.Connection, &r.RepoID,
		&r.SizeBytes, &r.CreatedAt, &r.LastUsedAt, &r.UseCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := enc.decodeInto(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// snapshotJSON holds the JSON columns of a snapshots row as scanned.
type snapshotJSON struct {
	lockfiles, inputs string
	ledger            sql.NullString
}

// decodeInto decodes the JSON columns into r and normalises its maps.
func (e snapshotJSON) decodeInto(r *SnapshotRecord) error {
	if e.lockfiles != "" {
		if err := json.Unmarshal([]byte(e.lockfiles), &r.LockfileHashes); err != nil {
			return fmt.Errorf("decode lockfile_hashes_json for %s: %w", r.Fingerprint, err)
		}
	}
	if e.inputs != "" && e.inputs != "{}" {
		if err := json.Unmarshal([]byte(e.inputs), &r.Inputs); err != nil {
			return fmt.Errorf("decode inputs_json for %s: %w", r.Fingerprint, err)
		}
	}
	if e.ledger.Valid {
		r.Ledger = &AppliedLedger{}
		if err := json.Unmarshal([]byte(e.ledger.String), r.Ledger); err != nil {
			return fmt.Errorf("decode ledger_json for %s: %w", r.Fingerprint, err)
		}
	}
	r.normalizeMaps()
	return nil
}

// normalizeMaps replaces nil map fields with empty ones so the record
// marshals as `{}` instead of `null`. The MCP output schemas are
// reflected off this struct and declare both maps as objects, so a nil
// map made `inputs_fingerprint` fail its own output validation for any
// snapshot with no input vectors — e.g. a dump-only template, whose row
// is recorded with nil Inputs (#25).
func (r *SnapshotRecord) normalizeMaps() {
	if r.LockfileHashes == nil {
		r.LockfileHashes = map[string]string{}
	}
	if r.Inputs == nil {
		r.Inputs = map[string]InputVector{}
	}
}

// LookupAndTouchSnapshot returns the snapshot row for `fingerprint` —
// bumping `last_used_at` + `use_count` in the same statement — or
// (nil, nil) if no row exists. Collapses the cache-hit path's lookup +
// touch into one round-trip, and marks the row most-recently-used
// atomically with reading it, so a concurrent EvictExcess can never
// observe the gap between the two and reap the template we are about
// to restore from.
func (s *Store) LookupAndTouchSnapshot(ctx context.Context, fingerprint string) (*SnapshotRecord, error) {
	row := s.DB.QueryRowContext(ctx, `
		UPDATE snapshots
		SET last_used_at = ?, use_count = use_count + 1
		WHERE fingerprint = ?
		RETURNING fingerprint, engine, engine_version, source_db, template_name,
		          migrations_hash, COALESCE(dump_hash,''), COALESCE(lockfile_hashes_json,'{}'),
		          COALESCE(inputs_json,'{}'), ledger_json,
		          COALESCE(size_bytes,0), created_at, last_used_at, use_count`,
		nowMillis(), fingerprint)
	var r SnapshotRecord
	var enc snapshotJSON
	err := row.Scan(&r.Fingerprint, &r.Engine, &r.EngineVersion, &r.SourceDB,
		&r.TemplateName, &r.MigrationsHash, &r.DumpHash, &enc.lockfiles, &enc.inputs, &enc.ledger,
		&r.SizeBytes, &r.CreatedAt, &r.LastUsedAt, &r.UseCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := enc.decodeInto(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// RecordSnapshot inserts (or updates on conflict) the snapshots row
// for a freshly built template. `sizeBytes` may be 0 if unknown.
//
// Engine is canonicalised on write so downstream switches (gc.go,
// branchstate.go, MCP tools) read the canonical Family label
// regardless of which alias the user wrote in `databases[].engine`.
// Pre-canonical rows still work because every reader runs
// engine.Canonical, but new writes converge on one form.
func (s *Store) RecordSnapshot(ctx context.Context, r SnapshotRecord) error {
	if fam, ok := engine.Canonical(r.Engine); ok {
		r.Engine = string(fam)
	}
	if r.LockfileHashes == nil {
		r.LockfileHashes = map[string]string{}
	}
	lockJSON, err := json.Marshal(r.LockfileHashes)
	if err != nil {
		return fmt.Errorf("encode lockfile_hashes: %w", err)
	}
	if r.Inputs == nil {
		r.Inputs = map[string]InputVector{}
	}
	inputsJSON, err := json.Marshal(r.Inputs)
	if err != nil {
		return fmt.Errorf("encode inputs_json: %w", err)
	}
	var ledgerJSON sql.NullString
	if r.Ledger != nil {
		b, err := json.Marshal(r.Ledger)
		if err != nil {
			return fmt.Errorf("encode ledger_json: %w", err)
		}
		ledgerJSON = sql.NullString{String: string(b), Valid: true}
	}
	now := nowMillis()
	if r.CreatedAt == 0 {
		r.CreatedAt = now
	}
	if r.LastUsedAt == 0 {
		r.LastUsedAt = now
	}
	var repoID any
	if r.RepoID > 0 {
		repoID = r.RepoID
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin recording the %s snapshot %s: %w", r.Engine, r.TemplateName, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO snapshots(fingerprint, engine, engine_version, source_db,
		                      template_name, migrations_hash, dump_hash,
		                      lockfile_hashes_json, inputs_json, ledger_json,
		                      size_bytes, created_at,
		                      last_used_at, use_count, repo_id, connection)
		VALUES (?, ?, ?, ?, ?, ?, NULLIF(?,''), ?, ?, ?, NULLIF(?,0), ?, ?, ?, ?, ?)
		ON CONFLICT(fingerprint) DO UPDATE SET
		    template_name        = excluded.template_name,
		    engine_version       = excluded.engine_version,
		    source_db            = excluded.source_db,
		    migrations_hash      = excluded.migrations_hash,
		    dump_hash             = excluded.dump_hash,
		    lockfile_hashes_json = excluded.lockfile_hashes_json,
		    inputs_json          = excluded.inputs_json,
		    ledger_json          = excluded.ledger_json,
		    size_bytes           = excluded.size_bytes,
		    last_used_at         = excluded.last_used_at,
		    repo_id              = excluded.repo_id,
		    connection           = excluded.connection`,
		r.Fingerprint, r.Engine, r.EngineVersion, r.SourceDB,
		r.TemplateName, r.MigrationsHash, r.DumpHash, string(lockJSON), string(inputsJSON), ledgerJSON,
		r.SizeBytes, r.CreatedAt, r.LastUsedAt, r.UseCount, repoID, r.Connection); err != nil {
		return fmt.Errorf("record the %s snapshot %s: %w", r.Engine, r.TemplateName, err)
	}
	if err := clearPending(ctx, tx, PendingCreate{
		Kind: PendingTemplate, Engine: engine.Family(r.Engine), Connection: r.Connection, Name: r.TemplateName,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit the %s snapshot %s: %w", r.Engine, r.TemplateName, err)
	}
	return nil
}

// CommandsHashKey is the well-known LockfileHashes map key that
// computeSnapshotKey stuffs the migrate+seed run/env hash under. It's
// the only non-input fold-in today; pulling it out as a constant lets
// FindAncestorSnapshot compare commands explicitly without having to
// distinguish "real input glob" entries from this synthetic one.
const CommandsHashKey = "__commands__"

// DumpOnlyMarkerKey tags a snapshot whose template holds the post-dump,
// pre-migrate, pre-seed state — the intermediate "dump-only" template
// the dump-only fast path clones from. Stored in LockfileHashes with
// value "1". These rows are intentionally excluded from ancestor
// lookups (they have empty Inputs, which would otherwise read as a
// prefix of every run and let an incremental build skip seed); only the
// exact-fingerprint LookupSnapshot path resolves them.
const DumpOnlyMarkerKey = "__dump_only__"

// FindAncestorSnapshot returns the cached snapshot that is the LONGEST
// content-prefix ancestor of the current run, or (nil, nil) when none
// qualifies. An ancestor is a row in the same repo with identical
// (engine, engine_version, dump_hash, commands_hash) where every input
// glob present in the candidate also appears in the current run AND
// the candidate's vector is a PREFIX of the current run's vector for
// that glob. The current run may carry additional entries at the end
// of any vector or additional input globs entirely — those represent
// the new files an incremental migrate will apply on top of the
// ancestor template.
//
// "Best" = the candidate whose Inputs collectively cover the most
// files (longest total vector). Returns (nil, nil) when no candidate
// is a STRICT ancestor — exact-equality matches are the
// LookupSnapshot cache-hit path, not an incremental case.
//
// Pure read: callers decide whether to act on the result.
func (s *Store) FindAncestorSnapshot(
	ctx context.Context,
	repoID int64,
	eng, engineVersion, dumpHash, currentCommandsHash string,
	currentInputs map[string]InputVector,
) (*SnapshotRecord, error) {
	cands, err := s.candidateSnapshots(ctx, repoID, eng, engineVersion, dumpHash)
	if err != nil {
		return nil, err
	}
	currentTotal := vectorTotalLen(currentInputs)
	var best *SnapshotRecord
	bestLen := -1
	for i := range cands {
		r := cands[i]
		// Commands must match exactly. A different migrate/seed run-
		// string or env would change which migrations get applied, so
		// the ancestor isn't a safe clone target.
		if r.LockfileHashes[CommandsHashKey] != currentCommandsHash {
			continue
		}
		if !vectorsAreAncestor(r.Inputs, currentInputs) {
			continue
		}
		total := vectorTotalLen(r.Inputs)
		// A candidate with the same total as current is an exact match
		// — that's the LookupSnapshot path. Strict prefix only.
		if total >= currentTotal {
			continue
		}
		if total > bestLen {
			bestCopy := r
			best = &bestCopy
			bestLen = total
		}
	}
	return best, nil
}

// RollbackAncestor is the snapshot FindRollbackAncestor picked, with the
// number of its migrations to unwind and the ledger left applied after
// unwinding them.
type RollbackAncestor struct {
	Snapshot SnapshotRecord
	Steps    int
	Kept     *AppliedLedger
}

// FindRollbackAncestor finds the prior snapshot best suited to a
// "rollback + re-migrate" rebuild after an EXISTING migration was
// edited mid-sequence. Unlike FindAncestorSnapshot — which
// requires a strict content-prefix (pure append) — this looks for a
// candidate that DIVERGES from the current inputs.
//
// Both the candidate's and the current run's per-glob vectors are merged
// into one global list ordered by file basename, because single-ledger
// frameworks roll back by a single global step count, not per-glob.
// Divergence is measured over the CANDIDATE's entries only: a migration
// present only in the current run (e.g. an earlier-dated file merged in
// from another branch) is pending, and the framework's migrate applies
// it whatever its date, so it never needs unwinding.
//
// The unwind order depends on the framework: Rails, Ecto and
// golang-migrate unwind by name (version), Laravel by batch and then by
// name. A template built incrementally holds later batches whose files
// can sort before files of earlier batches, so the two orders differ.
// Steps is the smallest count, covering every entry from the first one
// whose content changed or that the current run lacks, whose last
// Steps entries are the same migrations in both orders: unwinding them
// leaves the same applied set under either semantics. A candidate whose
// AppliedLedger is unknown is skipped. A candidate whose ledger
// divergence is insertions only yields Steps == 0.
//
// Globs in lockfileGlobs are not ledger entries: they are left out of
// the merged order and never counted as steps. A candidate whose ledger
// is a prefix of (or equal to) the current one but whose lockfiles
// differ is returned with Steps == 0 — the caller restores it and
// migrates forward without unwinding anything.
//
// Candidates whose ledger AND lockfiles both form a prefix of the
// current run are skipped (pure append / exact match are
// FindAncestorSnapshot's / LookupSnapshot's job), as are candidates
// whose unwound tail contains a migration the branch does not have
// on disk — a template built from a source AHEAD of the branch, or
// holding a file the branch removed. The branch has no down() for such
// an entry, and step-based CLIs skip it silently (Laravel prints
// "Migration not found" and exits 0), leaving its schema change applied
// while the rebuild still gets cached as a template. Returns (nil, nil)
// when no unwindable diverging candidate exists — prepare falls back to
// a cold build. The chosen candidate keeps the most of its migrations
// applied, then unwinds the fewest.
func (s *Store) FindRollbackAncestor(
	ctx context.Context,
	repoID int64,
	eng, engineVersion, dumpHash, currentCommandsHash string,
	lockfileGlobs map[string]struct{},
	currentInputs map[string]InputVector,
) (*RollbackAncestor, error) {
	cands, err := s.candidateSnapshots(ctx, repoID, eng, engineVersion, dumpHash)
	if err != nil {
		return nil, err
	}
	curLedger := mergeVectorsByBasename(withoutGlobs(currentInputs, lockfileGlobs))
	curNames := make(map[string]struct{}, len(curLedger))
	curHashes := make(map[string]string, len(curLedger))
	for _, fh := range curLedger {
		curNames[pathBase(fh.Path)] = struct{}{}
		curHashes[fh.Path] = fh.Hash
	}
	var best *RollbackAncestor
	bestKept := -1
	for i := range cands {
		r := &cands[i]
		if r.LockfileHashes[CommandsHashKey] != currentCommandsHash || r.Ledger == nil {
			continue
		}
		byName := mergeVectorsByBasename(withoutGlobs(r.Inputs, lockfileGlobs))
		if commonPrefixLen(byName, curLedger) == len(byName) &&
			lockfilesEqual(r.Inputs, currentInputs, lockfileGlobs) {
			continue
		}
		byBatch, ok := r.Ledger.batchOrder(byName)
		if !ok {
			continue
		}
		steps := agreedUnwindLen(byName, byBatch, len(byName)-unchangedLeadLen(byName, curHashes))
		kept := len(byName) - steps
		if !unwindableTail(byName[kept:], curNames) {
			continue
		}
		if kept > bestKept || (kept == bestKept && steps < best.Steps) {
			best = &RollbackAncestor{Snapshot: *r, Steps: steps, Kept: r.Ledger.retain(byName[:kept])}
			bestKept = kept
		}
	}
	return best, nil
}

// unchangedLeadLen returns how many leading entries of the merged
// candidate ledger the current run still holds, by path, with identical
// content. Entries present only in the current run do not end the run:
// they are pending migrations, not divergence.
func unchangedLeadLen(cand []FileHash, currentHashes map[string]string) int {
	for i := range cand {
		if h, ok := currentHashes[cand[i].Path]; !ok || h != cand[i].Hash {
			return i
		}
	}
	return len(cand)
}

// withoutGlobs returns m minus the entries keyed by a glob in drop.
func withoutGlobs(m map[string]InputVector, drop map[string]struct{}) map[string]InputVector {
	if len(drop) == 0 {
		return m
	}
	out := make(map[string]InputVector, len(m))
	for glob, v := range m {
		if _, skip := drop[glob]; !skip {
			out[glob] = v
		}
	}
	return out
}

// lockfilesEqual reports whether every lockfile glob carries the same
// file vector in a and b (absent on both sides counts as equal).
func lockfilesEqual(a, b map[string]InputVector, lockfileGlobs map[string]struct{}) bool {
	for glob := range lockfileGlobs {
		if !slices.Equal(a[glob], b[glob]) {
			return false
		}
	}
	return true
}

// unwindableTail reports whether every migration the rollback must
// unwind still has a file in the branch's current input set: the
// framework's step rollback resolves each ledger entry to a migration
// file by basename, and only a file on disk provides its down().
func unwindableTail(tail []FileHash, currentNames map[string]struct{}) bool {
	for i := range tail {
		if _, ok := currentNames[pathBase(tail[i].Path)]; !ok {
			return false
		}
	}
	return true
}

// candidateSnapshots runs the shared (repo, engine, version, dump)
// filter query and returns every matching snapshot row with its
// lockfile/inputs/ledger JSON decoded. Rows whose JSON fails to decode
// are skipped (mirrors the lenient behaviour of the prior inline loop).
func (s *Store) candidateSnapshots(
	ctx context.Context,
	repoID int64,
	eng, engineVersion, dumpHash string,
) ([]SnapshotRecord, error) {
	if fam, ok := engine.Canonical(eng); ok {
		eng = string(fam)
	}
	dumpArg := sql.NullString{String: dumpHash, Valid: dumpHash != ""}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT fingerprint, engine, engine_version, source_db, template_name,
		       migrations_hash, COALESCE(dump_hash,''), COALESCE(lockfile_hashes_json,'{}'),
		       COALESCE(inputs_json,'{}'), ledger_json,
		       COALESCE(size_bytes,0), created_at, last_used_at, use_count
		FROM snapshots
		WHERE repo_id = ?
		  AND engine = ?
		  AND engine_version = ?
		  AND COALESCE(dump_hash,'') = COALESCE(?,'')`, repoID, eng, engineVersion, dumpArg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []SnapshotRecord
	for rows.Next() {
		var r SnapshotRecord
		var enc snapshotJSON
		if err := rows.Scan(&r.Fingerprint, &r.Engine, &r.EngineVersion, &r.SourceDB,
			&r.TemplateName, &r.MigrationsHash, &r.DumpHash, &enc.lockfiles, &enc.inputs, &enc.ledger,
			&r.SizeBytes, &r.CreatedAt, &r.LastUsedAt, &r.UseCount); err != nil {
			return nil, err
		}
		if err := enc.decodeInto(&r); err != nil {
			continue
		}
		// Never offer a dump-only template as an ancestor: its empty
		// Inputs would read as a prefix of every run and an incremental
		// build off it would skip seed.
		if r.LockfileHashes[DumpOnlyMarkerKey] == "1" {
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// mergeVectorsByBasename flattens every per-glob InputVector into one
// list ordered by file basename. Migration filenames are timestamp- or
// sequence-prefixed, so basename order approximates the framework's
// single global ledger order across multiple migration dirs/globs. Ties
// on basename (rare — same filename under two globs) break by full path
// for determinism.
func mergeVectorsByBasename(m map[string]InputVector) []FileHash {
	var all []FileHash
	for _, v := range m {
		all = append(all, v...)
	}
	sort.SliceStable(all, func(i, j int) bool { return lessByBasename(all[i], all[j]) })
	return all
}

// lessByBasename orders entries by file basename, then by full path.
func lessByBasename(a, b FileHash) bool {
	ba, bb := pathBase(a.Path), pathBase(b.Path)
	if ba != bb {
		return ba < bb
	}
	return a.Path < b.Path
}

// commonPrefixLen returns the number of leading entries that are
// identical (path AND hash) in both merged vectors.
func commonPrefixLen(a, b []FileHash) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// pathBase returns the basename of a slash- or OS-separated relpath
// without importing path/filepath semantics that differ across OSes —
// InputVector paths are stored slash-normalised, but tolerate either.
func pathBase(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' || p[i] == '\\' {
			return p[i+1:]
		}
	}
	return p
}

// vectorTotalLen sums the lengths of every input vector — the metric
// used to pick the "longest" ancestor when more than one qualifies.
func vectorTotalLen(m map[string]InputVector) int {
	n := 0
	for _, v := range m {
		n += len(v)
	}
	return n
}

// vectorsAreAncestor reports whether `cand` is a per-input prefix of
// `current`. Every input glob present in `cand` must also be present
// in `current` with the candidate's entries appearing at the same
// positions; `current` may carry additional entries at the end or
// additional input globs entirely (those represent the new files an
// incremental migrate would apply on top of the ancestor).
func vectorsAreAncestor(cand, current map[string]InputVector) bool {
	for glob, cVec := range cand {
		curVec, ok := current[glob]
		if !ok {
			// Candidate has an input the current run doesn't — it's
			// not a subset of current's state, so not an ancestor.
			return false
		}
		if len(cVec) > len(curVec) {
			return false
		}
		for i := range cVec {
			if cVec[i] != curVec[i] {
				return false
			}
		}
	}
	return true
}

// SnapshotEvictionCandidate is the slim view returned by
// `ListLRUEvictable`: just the fields the GC needs to drop the
// template DB + the row.
type SnapshotEvictionCandidate struct {
	Fingerprint  string
	Engine       string
	TemplateName string
	SourceDB     string
	// Connection selects the server the template lives on (empty =
	// the singular connections block).
	Connection string
}

// ListLRUEvictable returns the snapshots above `cap` for a given
// repo, ordered by LRU (`last_used_at` ascending). Used by the
// inline GC fired after a fresh RecordSnapshot.
//
// `keep == 0` is treated as "no cap" and returns an empty slice
// (defense against a misconfigured config that would otherwise wipe
// every cached template).
func (s *Store) ListLRUEvictable(ctx context.Context, repoID int64, keep uint32) ([]SnapshotEvictionCandidate, error) {
	if keep == 0 || repoID == 0 {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT fingerprint, engine, template_name, source_db, connection
		FROM snapshots
		WHERE repo_id = ?
		ORDER BY last_used_at DESC
		LIMIT -1 OFFSET ?`, repoID, keep)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SnapshotEvictionCandidate
	for rows.Next() {
		var c SnapshotEvictionCandidate
		if err := rows.Scan(&c.Fingerprint, &c.Engine, &c.TemplateName, &c.SourceDB, &c.Connection); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListAllTemplateNames returns the template_name of every snapshot row
// across ALL repos. The orphan probe compares engine-side `_tm_*`
// namespaces against this set — a template the engine carries but no
// row references can never be cache-hit, restored from, or GC'd, so
// it's reclaimable junk.
func (s *Store) ListAllTemplateNames(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT template_name FROM snapshots`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// TouchSnapshot bumps `last_used_at` + `use_count` on a cache hit.
// Used by GC to keep an LRU ordering.
func (s *Store) TouchSnapshot(ctx context.Context, fingerprint string) error {
	_, err := s.DB.ExecContext(ctx, `
		UPDATE snapshots
		SET last_used_at = ?, use_count = use_count + 1
		WHERE fingerprint = ?`, nowMillis(), fingerprint)
	return err
}

// DeleteSnapshot drops a row by fingerprint. Called by GC after the
// underlying template DB is dropped from the engine.
func (s *Store) DeleteSnapshot(ctx context.Context, fingerprint string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM snapshots WHERE fingerprint = ?`, fingerprint)
	return err
}

// ListSnapshotsOlderThan returns every snapshot whose
// `last_used_at` is before `cutoffMillis`. Used by the
// max-age sweep.
func (s *Store) ListSnapshotsOlderThan(ctx context.Context, cutoffMillis int64) ([]SnapshotEvictionCandidate, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT fingerprint, engine, template_name, source_db, connection
		FROM snapshots
		WHERE last_used_at < ?
		ORDER BY last_used_at ASC`, cutoffMillis)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SnapshotEvictionCandidate
	for rows.Next() {
		var c SnapshotEvictionCandidate
		if err := rows.Scan(&c.Fingerprint, &c.Engine, &c.TemplateName, &c.SourceDB, &c.Connection); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SumSnapshotBytes returns COALESCE(SUM(size_bytes),0) across the
// template pool — used by the total-size sweep to decide whether
// eviction is needed.
func (s *Store) SumSnapshotBytes(ctx context.Context) (int64, error) {
	var sum int64
	row := s.DB.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(size_bytes),0) FROM snapshots`)
	if err := row.Scan(&sum); err != nil {
		return 0, err
	}
	return sum, nil
}

// ListSnapshotsForRepo returns every snapshot belonging to the given
// repo. Returns an empty slice when repoID is 0 so callers can't
// accidentally drop snapshots that predate the repo_id column being
// populated. Used by MCP `snapshots_purge` to wipe a repo's cache.
func (s *Store) ListSnapshotsForRepo(ctx context.Context, repoID int64) ([]SnapshotEvictionCandidate, error) {
	if repoID == 0 {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT fingerprint, engine, template_name, source_db, connection
		FROM snapshots
		WHERE repo_id = ?
		ORDER BY last_used_at ASC`, repoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SnapshotEvictionCandidate
	for rows.Next() {
		var c SnapshotEvictionCandidate
		if err := rows.Scan(&c.Fingerprint, &c.Engine, &c.TemplateName, &c.SourceDB, &c.Connection); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListSnapshotsBeyondPerSource returns the snapshots that exceed `keep`
// per source, where a "source" is the migration-content key
// (`migrations_hash`) — templates that share migration content but
// differ in dump/lockfile/engine-version pile up under one source as a
// project's deps churn. Within each source the `keep` most-recently-used
// rows are retained; the rest (LRU) are returned for eviction.
//
// `keep == 0` is treated as "no limit" and returns an empty slice — a
// guard against a misconfigured 0 wiping every cached template (mirrors
// ListLRUEvictable's cap==0 guard).
//
// Implemented with a correlated count rather than a window function so
// it works regardless of the bundled SQLite version: a row is beyond the
// limit when at least `keep` siblings in the same source are strictly
// newer (ties broken deterministically by fingerprint).
func (s *Store) ListSnapshotsBeyondPerSource(ctx context.Context, keep uint32) ([]SnapshotEvictionCandidate, error) {
	if keep == 0 {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT fingerprint, engine, template_name, source_db, connection
		FROM snapshots s
		WHERE (
			SELECT COUNT(*) FROM snapshots s2
			WHERE s2.migrations_hash = s.migrations_hash
			  AND (s2.last_used_at > s.last_used_at
			       OR (s2.last_used_at = s.last_used_at AND s2.fingerprint > s.fingerprint))
		) >= ?
		ORDER BY migrations_hash, last_used_at ASC`, keep)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SnapshotEvictionCandidate
	for rows.Next() {
		var c SnapshotEvictionCandidate
		if err := rows.Scan(&c.Fingerprint, &c.Engine, &c.TemplateName, &c.SourceDB, &c.Connection); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListSnapshotsLargestLRU returns every snapshot ordered by
// (size_bytes DESC, last_used_at ASC). The size-sweep iterates and
// drops from the top until total falls below the cap.
func (s *Store) ListSnapshotsLargestLRU(ctx context.Context) ([]SnapshotEvictionCandidate, []int64, error) {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT fingerprint, engine, template_name, source_db, connection, COALESCE(size_bytes,0)
		FROM snapshots
		ORDER BY COALESCE(size_bytes,0) DESC, last_used_at ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var (
		cands []SnapshotEvictionCandidate
		sizes []int64
	)
	for rows.Next() {
		var c SnapshotEvictionCandidate
		var sz int64
		if err := rows.Scan(&c.Fingerprint, &c.Engine, &c.TemplateName, &c.SourceDB, &c.Connection, &sz); err != nil {
			return nil, nil, err
		}
		cands = append(cands, c)
		sizes = append(sizes, sz)
	}
	return cands, sizes, rows.Err()
}
