package setup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/fs_clone"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/store"
)

// Seed copies a due setup step's outputs into wtRoot by reflink from a
// donor worktree of the same repo. It returns the donor path and the
// number of files copied, or empty values when no seeding happened.
// Busy reports whether a worktree has a finalize or teardown in flight
// and must not be used as a donor.
func Seed(
	ctx context.Context,
	st *store.Store,
	repoID int64,
	wtRoot, step string,
	spec config.SetupStep,
	hash string,
	busy func(path string) bool,
) (donor string, files int, err error) {
	return seed(ctx, st, repoID, wtRoot, step, spec, hash, busy, fs_clone.Supported)
}

func seed(
	ctx context.Context,
	st *store.Store,
	repoID int64,
	wtRoot, step string,
	spec config.SetupStep,
	hash string,
	busy func(path string) bool,
	supported func(srcDir, dstDir string) bool,
) (donor string, files int, err error) {
	if st == nil {
		return "", 0, fmt.Errorf("seed setup step %s: no store", step)
	}
	if len(spec.Outputs) == 0 {
		return "", 0, nil
	}
	present, err := anyOutputExists(wtRoot, step, spec.Outputs)
	if err != nil {
		return "", 0, fmt.Errorf("seed setup step %s: %w", step, err)
	}
	if present {
		return "", 0, nil
	}
	chosen, err := chooseDonor(ctx, st, repoID, wtRoot, step, spec.Outputs, hash, busy, supported)
	if err != nil {
		return "", 0, fmt.Errorf("seed setup step %s: %w", step, err)
	}
	if chosen.row.ID == 0 {
		return "", 0, nil
	}
	wtID, err := targetWorktreeID(ctx, st, wtRoot)
	if err != nil {
		return "", 0, fmt.Errorf("seed setup step %s: %w", step, err)
	}
	rid := run_id.From(ctx)
	if rid == "" {
		rid = run_id.New()
	}
	started := time.Now()
	copied, err := copyOutputs(ctx, chosen.row.Path, wtRoot, step, spec.Outputs, rid)
	if err != nil {
		return "", 0, fmt.Errorf("seed setup step %s from %s: %w", step, chosen.row.Path, err)
	}
	elapsed := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtSetupSeed,
		fmt.Sprintf("seeded %s from %s: %d files", step, chosen.row.Path, copied),
		repoID, wtID, "", elapsed, map[string]any{
			"step":        step,
			"donor":       chosen.row.Path,
			"files":       copied,
			"duration_ms": elapsed,
			"exact":       chosen.exact,
		})
	return chosen.row.Path, copied, nil
}

func anyOutputExists(wtRoot, step string, outputs []string) (bool, error) {
	for _, out := range outputs {
		path, err := outputPath(wtRoot, step, out)
		if err != nil {
			return false, err
		}
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false, fmt.Errorf("check the output %q of setup step %s: %w", out, step, err)
		}
		return true, nil
	}
	return false, nil
}

type seedDonor struct {
	row   store.WorktreeRow
	exact bool
}

func chooseDonor(
	ctx context.Context,
	st *store.Store,
	repoID int64,
	wtRoot, step string,
	outputs []string,
	hash string,
	busy func(path string) bool,
	supported func(srcDir, dstDir string) bool,
) (seedDonor, error) {
	rows, err := st.SetupStepDonors(ctx, repoID, step, hash)
	if err != nil {
		return seedDonor{}, fmt.Errorf("list donor worktrees: %w", err)
	}
	mainRow, err := st.LookupMainWorktree(ctx, repoID)
	if err != nil {
		return seedDonor{}, fmt.Errorf("look up the main worktree: %w", err)
	}
	candidates, err := orderDonors(ctx, st, rows, mainRow, wtRoot, step, hash)
	if err != nil {
		return seedDonor{}, err
	}
	for _, c := range candidates {
		if busy != nil && busy(c.row.Path) {
			continue
		}
		ok, err := donorHasOutputs(c.row.Path, step, outputs)
		if err != nil {
			return seedDonor{}, err
		}
		if !ok {
			continue
		}
		if !supported(c.row.Path, wtRoot) {
			continue
		}
		return c, nil
	}
	return seedDonor{}, nil
}

func orderDonors(
	ctx context.Context,
	st *store.Store,
	rows []store.WorktreeRow,
	mainRow store.WorktreeRow,
	wtRoot, step, hash string,
) ([]seedDonor, error) {
	var exact, others []seedDonor
	var mainDonor *seedDonor
	for _, row := range rows {
		if sameWorktreePath(row.Path, wtRoot) {
			continue
		}
		d := seedDonor{row: row, exact: row.InputsHash == hash}
		if mainRow.ID != 0 && row.ID == mainRow.ID {
			copied := d
			mainDonor = &copied
		}
		if d.exact {
			exact = append(exact, d)
		} else {
			others = append(others, d)
		}
	}
	if mainRow.ID != 0 && !sameWorktreePath(mainRow.Path, wtRoot) && mainDonor == nil {
		mainHash, err := st.SetupStepHash(ctx, mainRow.ID, step)
		if err != nil {
			return nil, fmt.Errorf("read the recorded hash of setup step %s in the main worktree: %w", step, err)
		}
		mainDonor = &seedDonor{row: mainRow, exact: mainHash == hash}
	}
	ordered := append([]seedDonor{}, exact...)
	if mainDonor != nil && mainDonor.exact && !containsDonor(ordered, mainDonor.row.ID) {
		ordered = append(ordered, *mainDonor)
	}
	if mainDonor != nil && !mainDonor.exact {
		others = slices.DeleteFunc(others, func(d seedDonor) bool { return d.row.ID == mainDonor.row.ID })
		ordered = append(ordered, *mainDonor)
	}
	ordered = append(ordered, others...)
	return ordered, nil
}

func containsDonor(donors []seedDonor, id int64) bool {
	for _, d := range donors {
		if d.row.ID == id {
			return true
		}
	}
	return false
}

func sameWorktreePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func donorHasOutputs(root, step string, outputs []string) (bool, error) {
	for _, out := range outputs {
		path, err := outputPath(root, step, out)
		if err != nil {
			return false, err
		}
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, fmt.Errorf("check the output %q of setup step %s in donor %s: %w", out, step, root, err)
		}
	}
	return true, nil
}

func targetWorktreeID(ctx context.Context, st *store.Store, wtRoot string) (int64, error) {
	row, err := st.LookupActiveWorktreeByPath(ctx, wtRoot)
	if err != nil {
		return 0, fmt.Errorf("look up the worktree at %s: %w", wtRoot, err)
	}
	if row.ID == 0 {
		return 0, fmt.Errorf("worktree at %s is not registered", wtRoot)
	}
	return row.ID, nil
}

func copyOutputs(
	ctx context.Context,
	donorRoot, wtRoot, step string,
	outputs []string,
	rid string,
) (int, error) {
	total := 0
	for _, out := range outputs {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		src, err := outputPath(donorRoot, step, out)
		if err != nil {
			return total, err
		}
		dst, err := outputPath(wtRoot, step, out)
		if err != nil {
			return total, err
		}
		info, err := os.Lstat(src)
		if err != nil {
			return total, fmt.Errorf("stat output %q in donor %s: %w", out, donorRoot, err)
		}
		tmp := dst + ".tmp-" + rid
		if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
			return total, fmt.Errorf("create the parent of %s: %w", tmp, err)
		}
		files, _, err := fs_clone.CopyTree(ctx, src, tmp, info)
		if err != nil {
			_ = os.RemoveAll(tmp)
			return total, fmt.Errorf("copy output %q from %s to %s: %w", out, src, tmp, err)
		}
		if err := ctx.Err(); err != nil {
			_ = os.RemoveAll(tmp)
			return total, err
		}
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.RemoveAll(tmp)
			return total, fmt.Errorf("move output %q into %s: %w", out, dst, err)
		}
		total += files
	}
	return total, nil
}
