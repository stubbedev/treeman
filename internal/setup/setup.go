// Package setup decides which configured setup steps are due for a
// worktree and computes the inputs hash recorded for each.
package setup

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"lukechampine.com/blake3"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

// Hash returns the BLAKE3-256 hex digest of a setup step's definition
// and the sorted relpath:hash lines of the input files its globs match.
func Hash(ctx context.Context, st *store.Store, wtRoot string, step config.SetupStep) (string, error) {
	definition, err := json.Marshal(step.Action)
	if err != nil {
		return "", fmt.Errorf("encode the definition of the setup step: %w", err)
	}
	matches := map[string]struct{}{}
	for _, glob := range step.Inputs {
		paths, err := doublestar.FilepathGlob(filepath.Join(wtRoot, glob))
		if err != nil {
			return "", fmt.Errorf("expand input glob %q of the setup step: %w", glob, err)
		}
		for _, p := range paths {
			matches[p] = struct{}{}
		}
	}
	absPaths := slices.Sorted(maps.Keys(matches))
	lines := make([]string, 0, len(absPaths))
	if len(absPaths) > 0 {
		if st == nil {
			return "", fmt.Errorf("hash the %d input files of the setup step: no store", len(absPaths))
		}
		hashes, err := st.BatchHashedFiles(ctx, absPaths)
		if err != nil {
			return "", fmt.Errorf("hash the %d input files of the setup step: %w", len(absPaths), err)
		}
		for abs, hash := range hashes {
			rel, err := filepath.Rel(wtRoot, abs)
			if err != nil {
				return "", fmt.Errorf("make the input path %s relative to %s: %w", abs, wtRoot, err)
			}
			lines = append(lines, filepath.ToSlash(rel)+":"+hash)
		}
	}
	sort.Strings(lines)
	h := blake3.New(32, nil)
	_, _ = h.Write(definition)
	_, _ = h.Write([]byte{0})
	for _, line := range lines {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Due returns the sorted names of the steps that must run in worktree
// wtID and the hash computed for every configured step before it ran.
// A step without inputs always runs.
func Due(
	ctx context.Context,
	st *store.Store,
	wtRoot string,
	wtID int64,
	steps map[string]config.SetupStep,
) (due []string, hashes map[string]string, err error) {
	if st == nil {
		return nil, nil, errors.New("decide the due setup steps: no store")
	}
	recorded, err := st.SetupStepHashes(ctx, wtID)
	if err != nil {
		return nil, nil, fmt.Errorf("decide the due setup steps: %w", err)
	}
	return decide(ctx, st, wtRoot, steps, recorded, false)
}

// AllDue returns every configured step's name sorted and its hash; it
// ignores the recorded hashes so every step runs again.
func AllDue(
	ctx context.Context,
	st *store.Store,
	wtRoot string,
	steps map[string]config.SetupStep,
) (due []string, hashes map[string]string, err error) {
	return decide(ctx, st, wtRoot, steps, nil, true)
}

func decide(
	ctx context.Context,
	st *store.Store,
	wtRoot string,
	steps map[string]config.SetupStep,
	recorded map[string]string,
	ignoreRecorded bool,
) (due []string, hashes map[string]string, err error) {
	names := slices.Sorted(maps.Keys(steps))
	hashes = make(map[string]string, len(names))
	due = make([]string, 0, len(names))
	for _, name := range names {
		step := steps[name]
		hash, err := Hash(ctx, st, wtRoot, step)
		if err != nil {
			return nil, nil, fmt.Errorf("setup step %s: %w", name, err)
		}
		hashes[name] = hash
		if ignoreRecorded || len(step.Inputs) == 0 || recorded[name] != hash {
			due = append(due, name)
			continue
		}
		ok, err := outputsExist(wtRoot, name, step.Outputs)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			due = append(due, name)
		}
	}
	return due, hashes, nil
}

func outputsExist(wtRoot, step string, outputs []string) (bool, error) {
	for _, out := range outputs {
		path, err := outputPath(wtRoot, step, out)
		if err != nil {
			return false, err
		}
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, fmt.Errorf("check the output %q of setup step %s: %w", out, step, err)
		}
	}
	return true, nil
}

func outputPath(wtRoot, step, out string) (string, error) {
	if out == "" {
		return "", fmt.Errorf("setup step %s: an output path must not be empty", step)
	}
	if filepath.IsAbs(out) || strings.HasPrefix(out, "/") || strings.HasPrefix(out, `\`) {
		return "", fmt.Errorf("setup step %s: output %q must be a relative path inside the worktree", step, out)
	}
	for seg := range strings.SplitSeq(strings.ReplaceAll(out, `\`, "/"), "/") {
		if seg == ".." {
			return "", fmt.Errorf("setup step %s: output %q must not escape the worktree", step, out)
		}
	}
	return filepath.Join(wtRoot, filepath.FromSlash(out)), nil
}
