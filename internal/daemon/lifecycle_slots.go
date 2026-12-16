package daemon

import (
	"context"
	"fmt"
	"sync"
)

type lifecycleSlots struct {
	mu      sync.Mutex
	limit   uint
	held    uint
	changed chan struct{}
}

func newLifecycleSlots(n uint) *lifecycleSlots {
	s := &lifecycleSlots{changed: make(chan struct{})}
	s.resize(n)
	return s
}

func (s *lifecycleSlots) resize(n uint) {
	if n == 0 {
		panic("daemon: lifecycle slots must be at least 1")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limit = n
	s.broadcastLocked()
}

func (s *lifecycleSlots) acquire(ctx context.Context, onQueued func()) (release func(), err error) {
	changed, ok := s.tryAcquire()
	if ok {
		return s.releaser(), nil
	}
	onQueued()
	for {
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for one of the daemon's %d lifecycle slots: %w", s.capacity(), context.Cause(ctx))
		}
		if changed, ok = s.tryAcquire(); ok {
			return s.releaser(), nil
		}
	}
}

func (s *lifecycleSlots) tryAcquire() (changed <-chan struct{}, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held >= s.limit {
		return s.changed, false
	}
	s.held++
	return nil, true
}

func (s *lifecycleSlots) releaser() func() {
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.held--
		s.broadcastLocked()
	})
}

func (s *lifecycleSlots) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *lifecycleSlots) capacity() uint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limit
}

func queuedPayload(ctx context.Context, wtPath string) map[string]any {
	payload := map[string]any{"worktree_path": wtPath}
	if t, ok := ctx.Value(triggerKey{}).(trigger); ok {
		payload["trigger"] = t
	}
	return payload
}

func (s *lifecycleSlots) queuedMessage() string {
	return fmt.Sprintf("queued: all %d lifecycle slots are busy (daemon.lifecycle_slots)", s.capacity())
}
