// Package ports allocates per-worktree TCP-port assignments declared
// in the top-level `ports:` block of `.treeman.yaml`.
//
// Allocation is two-phase per slot:
//
//  1. Skip every port already recorded in `worktree_ports` for a live
//     worktree in the same repo + slot (DB-level reservation).
//  2. Probe the remaining candidates by attempting a brief TCP listen
//     on 127.0.0.1 — only ports that no other process currently holds
//     are returned (OS-level liveness check).
//
// The DB step prevents allocation collisions across worktrees the
// daemon manages; the listen probe also rejects ports that a
// non-treeman process happens to be using. The latter is a best-
// effort safety net — between the probe and the actual app server
// binding the port, a third process could swoop in. The allocator
// reports success once the row is written; a subsequent bind failure
// is the user's to retry.
//
// Probe time is bounded by ProbeTimeout (default 100 ms) so a single
// stuck firewall rule can't stall `wt create` indefinitely.
package ports

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

// ProbeTimeout caps the per-port TCP-listen probe. 100 ms is plenty
// on a healthy local stack; longer waits indicate the kernel is
// refusing the bind (firewall, SELinux, port < 1024 without privs)
// which we treat as "this port is unusable" rather than the more
// optimistic "give it more time".
var ProbeTimeout = 100 * time.Millisecond

// Allocation pairs a slot name with the port treeman picked for it.
type Allocation struct {
	Name string
	Port uint16
}

// Allocator owns the policy for choosing ports. The default
// implementation walks each slot's range sequentially; callers can
// substitute a deterministic-test allocator (or a hash-based one)
// without re-implementing the SQLite plumbing.
type Allocator interface {
	// Allocate returns one port per declared slot, in slot-name
	// alphabetical order. Each returned port is reserved in the
	// `worktree_ports` table against (repoID, worktreeID, name).
	// On any per-slot failure, every port allocated earlier in the
	// same call is released so the worktree doesn't end up with a
	// half-populated port map.
	Allocate(ctx context.Context, st *store.Store, cfg *config.Config, repoID, worktreeID int64) ([]Allocation, error)
}

// New returns the default sequential-scan Allocator.
func New() Allocator { return defaultAllocator{} }

type defaultAllocator struct{}

// Allocate walks every declared port slot in alphabetical order and
// reserves a free port per slot. For the main worktree it records each
// slot's declared main port instead and skips slots without one.
//
// Idempotent: a slot the worktree already holds is left untouched and
// its existing port is returned as-is. This lets the call run on every
// finalize — the CLI allocates up front, then the daemon's
// FinalizeWorktree (including the lifecycle-watcher path for an external
// `git worktree add`) calls Allocate again to fill in any slots that
// were never assigned, without clobbering or double-allocating the ones
// that were.
func (defaultAllocator) Allocate(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	repoID, worktreeID int64,
) ([]Allocation, error) {
	slots := cfg.PortSlotNames()
	if len(slots) == 0 {
		return nil, nil
	}
	row, err := st.ActiveWorktreeByID(ctx, worktreeID)
	if err != nil {
		return nil, fmt.Errorf("read worktree %d to allocate its ports: %w", worktreeID, err)
	}
	if row.IsMain {
		return SyncMain(ctx, st, cfg, repoID, worktreeID)
	}
	existing, err := st.LoadWorktreePorts(ctx, worktreeID)
	if err != nil {
		return nil, err
	}
	out := make([]Allocation, 0, len(slots))
	var allocatedThisCall []string
	for _, name := range slots {
		if port, held := existing[name]; held {
			out = append(out, Allocation{Name: name, Port: port})
			continue
		}
		spec := cfg.Ports[name]
		port, reused, err := allocateOne(ctx, st, repoID, worktreeID, name, spec)
		if err != nil {
			return rollbackPorts(ctx, st, worktreeID, allocatedThisCall, fmt.Errorf("allocate port %q: %w", name, err))
		}
		if !reused {
			allocatedThisCall = append(allocatedThisCall, name)
		}
		out = append(out, Allocation{Name: name, Port: port})
	}
	return out, nil
}

// SyncMain makes the main worktree's port rows match the declared main
// ports: changing a slot releases its old row before recording the new
// one, a slot without a main port holds none, and slots no longer
// declared are released. Main ports are recorded without the free-port
// probe because the developer's own server may be listening on them.
func SyncMain(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	repoID, worktreeID int64,
) ([]Allocation, error) {
	slots := cfg.PortSlotNames()
	desired := cfg.MainPorts()
	existing, err := st.LoadWorktreePorts(ctx, worktreeID)
	if err != nil {
		return nil, fmt.Errorf("read the ports of main worktree %d: %w", worktreeID, err)
	}
	removed := make(map[string]uint16)
	for _, name := range store.SortedSlotNames(existing) {
		if desired[name] == existing[name] {
			continue
		}
		if err := st.ReleaseWorktreePort(ctx, worktreeID, name); err != nil {
			return rollbackMainPorts(ctx, st, repoID, worktreeID, nil, removed,
				fmt.Errorf("release old main port slot %q of worktree %d: %w", name, worktreeID, err))
		}
		removed[name] = existing[name]
	}
	out := make([]Allocation, 0, len(desired))
	var allocatedThisCall []string
	for _, name := range slots {
		port, ok := desired[name]
		if !ok {
			continue
		}
		if existing[name] == port {
			out = append(out, Allocation{Name: name, Port: port})
			continue
		}
		switch err := st.AllocateWorktreePort(ctx, repoID, worktreeID, name, port); {
		case err == nil:
			allocatedThisCall = append(allocatedThisCall, name)
			out = append(out, Allocation{Name: name, Port: port})
		case errors.Is(err, store.ErrSlotHeld):
			held, herr := st.LookupWorktreePort(ctx, worktreeID, name)
			if herr != nil {
				return rollbackMainPorts(ctx, st, repoID, worktreeID, allocatedThisCall, removed,
					fmt.Errorf("look up main port slot %q of worktree %d after a concurrent allocation: %w", name, worktreeID, herr))
			}
			if held == 0 {
				return rollbackMainPorts(ctx, st, repoID, worktreeID, allocatedThisCall, removed,
					fmt.Errorf("main port slot %q of worktree %d vanished after a concurrent allocation", name, worktreeID))
			}
			out = append(out, Allocation{Name: name, Port: held})
		case errors.Is(err, store.ErrPortInUse):
			return rollbackMainPorts(ctx, st, repoID, worktreeID, allocatedThisCall, removed,
				fmt.Errorf("allocate main port %q: port %d is already held by another worktree", name, port))
		default:
			return rollbackMainPorts(ctx, st, repoID, worktreeID, allocatedThisCall, removed,
				fmt.Errorf("allocate main port %q: %w", name, err))
		}
	}
	return out, nil
}

func rollbackMainPorts(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	allocated []string,
	removed map[string]uint16,
	cause error,
) ([]Allocation, error) {
	_, cause = rollbackPorts(ctx, st, worktreeID, allocated, cause)
	for _, name := range store.SortedSlotNames(removed) {
		switch err := st.AllocateWorktreePort(ctx, repoID, worktreeID, name, removed[name]); {
		case err == nil, errors.Is(err, store.ErrSlotHeld):
		default:
			cause = errors.Join(cause, fmt.Errorf(
				"restore main port slot %q (%d) of worktree %d: %w",
				name, removed[name], worktreeID, err,
			))
		}
	}
	return nil, cause
}

func rollbackPorts(
	ctx context.Context,
	st *store.Store,
	worktreeID int64,
	allocated []string,
	cause error,
) ([]Allocation, error) {
	for _, name := range allocated {
		if err := st.ReleaseWorktreePort(ctx, worktreeID, name); err != nil {
			cause = errors.Join(cause, fmt.Errorf("roll back port slot %q of worktree %d: %w", name, worktreeID, err))
		}
	}
	return nil, cause
}

// allocateOne reserves one free port for (repoID, worktreeID, name)
// from spec.Range. Returns ErrExhausted when every port in the range
// is reserved — by any worktree of any repo, for any slot — or bound
// by a foreign process.
//
// The reused return is true when a concurrent allocate pass for the
// same worktree already claimed the slot: instead of failing, the port
// that pass recorded is looked up and returned. The caller uses the
// flag to keep that row out of its rollback set.
func allocateOne(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	name string,
	spec config.PortSpec,
) (uint16, bool, error) {
	used, err := st.ListHeldPorts(ctx, spec.Range.Min, spec.Range.Max)
	if err != nil {
		return 0, false, err
	}
	// Iterate with an int so candidate == 65535 + 1 doesn't wrap a
	// uint16 back to 0 and loop forever.
	for p := int(spec.Range.Min); p <= int(spec.Range.Max); p++ {
		candidate := uint16(p) //nolint:gosec // p bounded by uint16 Range.Max; cannot overflow
		if _, taken := used[candidate]; taken {
			continue
		}
		if !portFree(ctx, candidate) {
			continue
		}
		switch err := st.AllocateWorktreePort(ctx, repoID, worktreeID, name, candidate); {
		case err == nil:
			return candidate, false, nil
		case errors.Is(err, store.ErrSlotHeld):
			// A concurrent allocate pass for this same worktree won the
			// insert race for this slot. Reuse the port it recorded
			// rather than failing the create.
			held, herr := st.LookupWorktreePort(ctx, worktreeID, name)
			if herr != nil {
				return 0, false, herr
			}
			if held > 0 {
				return held, true, nil
			}
			// Row vanished between conflict and lookup (teardown race);
			// fall through and try the next candidate.
			continue
		case errors.Is(err, store.ErrPortInUse):
			// Race: another worktree create grabbed this port between
			// ListHeldPorts and AllocateWorktreePort. Try the next.
			continue
		default:
			return 0, false, err
		}
	}
	return 0, false, fmt.Errorf("%w: slot %q range [%d, %d]", ErrExhausted, name, spec.Range.Min, spec.Range.Max)
}

// ErrExhausted reports that no free port remains in a slot's range.
var ErrExhausted = errors.New("port range exhausted")

// portFree reports whether 127.0.0.1:port is currently bindable.
// Deterministic bind failures — the port held by another process,
// privileged-port denial, unbindable address — return false on the
// first attempt; only unrecognized error classes retry until
// ProbeTimeout, so a foreign listener in the range no longer costs
// allocateOne its full budget per candidate.
func portFree(ctx context.Context, port uint16) bool {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp4", addr)
	if err == nil {
		_ = l.Close()
		return true
	}
	if deterministicBindFailure(err) {
		return false
	}
	// Unknown error class: retry briefly in case it's transient.
	deadline := time.Now().Add(ProbeTimeout)
	for {
		time.Sleep(5 * time.Millisecond)
		l, err := lc.Listen(ctx, "tcp4", addr)
		if err == nil {
			_ = l.Close()
			return true
		}
		if deterministicBindFailure(err) || time.Now().After(deadline) {
			return false
		}
	}
}

// deterministicBindFailure reports whether a listen error can't clear
// by retrying. Go's listener sets SO_REUSEADDR, so even a TIME_WAIT
// entry can't turn a retry into a success — a held port stays held.
func deterministicBindFailure(err error) bool {
	if oe, ok := errors.AsType[*net.OpError](err); ok {
		err = oe.Err
		if se, ok := errors.AsType[*os.SyscallError](err); ok {
			err = se.Err
		}
	}
	return errors.Is(err, syscall.EADDRINUSE) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EADDRNOTAVAIL)
}

// FormatSummary returns a single-line "ports: name=port name=port"
// summary, ordered by slot name. Empty string when no allocations.
// Used by `wt create` stdout + `wt show`.
func FormatSummary(allocs []Allocation) string {
	if len(allocs) == 0 {
		return ""
	}
	out := "ports:"
	var outSb164 strings.Builder
	for _, a := range allocs {
		outSb164.WriteString(" " + a.Name + "=" + strconv.Itoa(int(a.Port)))
	}
	out += outSb164.String()
	return out
}
