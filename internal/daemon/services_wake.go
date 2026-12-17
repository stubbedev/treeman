package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/services/redis_wake"
	"github.com/stubbedev/treeman/internal/store"
)

type wakeBinding struct {
	watcherKey string
	conn       config.RedisConn
	sub        redis_wake.Subscription
}

func (b wakeBinding) sameSpec(other wakeBinding) bool {
	return b.watcherKey == other.watcherKey && b.sub.DB == other.sub.DB && b.sub.Pattern == other.sub.Pattern
}

type redisWakeHandle struct {
	watcher *redis_wake.Watcher
	cancel  context.CancelFunc
	done    chan struct{}
	subs    map[string]struct{}
}

func redisConnectionKey(c config.RedisConn) string {
	return strings.Join([]string{
		c.URL,
		c.Container,
		c.ComposeService,
		c.ComposeProject,
		c.ContainerEngine,
		c.Network,
	}, "\x00")
}

func wakeSubscriptionID(wtPath, service string) string {
	return wtPath + "\x00" + service
}

func (sm *serviceManager) wakeDesired(w serviceWorktree, cfg *config.Config) map[string]wakeBinding {
	out := map[string]wakeBinding{}
	for _, id := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[id]
		if svc.Wake == nil || svc.Wake.Redis == nil {
			continue
		}
		target, err := cfg.ResolveRedisWake(*svc.Wake.Redis, w.slug.Value)
		if err != nil {
			sm.report(w, id, fmt.Errorf("services.%s.wake: %w", id, err))
			continue
		}
		subID := wakeSubscriptionID(w.wtPath, id)
		wi, svcID := w, id
		out[subID] = wakeBinding{
			watcherKey: redisConnectionKey(*target.Conn),
			conn:       *target.Conn,
			sub: redis_wake.Subscription{
				ID:      subID,
				DB:      target.DB,
				Pattern: target.Keys,
				OnEvent: func() {
					safeGo(services.GoLabelWake, wi.wtPath, func() { sm.wakeFromRedis(wi, svcID) })
				},
				OnError: func(err error) {
					sm.reportWake(wi, svcID, err)
				},
			},
		}
	}
	return out
}

func (sm *serviceManager) wakeFromRedis(w serviceWorktree, service string) {
	set := sm.get(w.wtPath)
	if set == nil {
		return
	}
	if err := set.Wake(sm.bg, service); err != nil {
		slog.Warn("services: wake", "wt", w.wtPath, "service", service, "err", err)
	}
}

func (sm *serviceManager) reportWake(w serviceWorktree, service string, err error) {
	payload := map[string]any{
		"worktree_id": w.wtID,
		"service":     service,
		"reason":      "wake",
		"error":       err.Error(),
	}
	_ = sm.st.Store.WriteEvent(context.WithoutCancel(sm.bg), store.LevelError, store.EvtServiceError,
		err.Error(), w.repoID, w.wtID, "", 0, payload)
}

func (sm *serviceManager) reconcileWake(w serviceWorktree, cfg *config.Config) {
	desired := sm.wakeDesired(w, cfg)
	sm.wakeMu.Lock()
	defer sm.wakeMu.Unlock()
	old := sm.wakeWorktrees[w.wtPath]
	next := make(map[string]wakeBinding, len(desired))
	for _, id := range slices.Sorted(maps.Keys(desired)) {
		want := desired[id]
		if have, ok := old[id]; ok && have.sameSpec(want) {
			next[id] = have
			continue
		}
		if have, ok := old[id]; ok {
			sm.removeWakeBindingLocked(have)
		}
		sm.addWakeBindingLocked(w.wtPath, want)
		next[id] = want
	}
	for _, id := range slices.Sorted(maps.Keys(old)) {
		if _, keep := next[id]; keep {
			continue
		}
		if _, still := desired[id]; still {
			continue
		}
		sm.removeWakeBindingLocked(old[id])
	}
	if len(next) == 0 {
		delete(sm.wakeWorktrees, w.wtPath)
	} else {
		sm.wakeWorktrees[w.wtPath] = next
	}
}

func (sm *serviceManager) addWakeBindingLocked(wtPath string, b wakeBinding) {
	h := sm.wakeWatchers[b.watcherKey]
	if h == nil {
		ctx, cancel := context.WithCancel(sm.bg)
		watcher := redis_wake.NewWatcher(b.conn, nil)
		h = &redisWakeHandle{
			watcher: watcher,
			cancel:  cancel,
			done:    make(chan struct{}),
			subs:    map[string]struct{}{},
		}
		sm.wakeWatchers[b.watcherKey] = h
		h.watcher.Add(b.sub)
		h.subs[b.sub.ID] = struct{}{}
		handle := h
		safeGo(services.GoLabelWake, wtPath, func() {
			defer close(handle.done)
			handle.watcher.Run(ctx)
		})
		return
	}
	h.watcher.Add(b.sub)
	h.subs[b.sub.ID] = struct{}{}
}

func (sm *serviceManager) removeWakeBindingLocked(b wakeBinding) {
	h := sm.wakeWatchers[b.watcherKey]
	if h == nil {
		return
	}
	h.watcher.Remove(b.sub.ID)
	delete(h.subs, b.sub.ID)
	if len(h.subs) != 0 {
		return
	}
	delete(sm.wakeWatchers, b.watcherKey)
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		slog.Warn("services: redis wake watcher did not stop", "connection", b.watcherKey)
	}
}

func (sm *serviceManager) closeWake(wtPath string) {
	sm.wakeMu.Lock()
	defer sm.wakeMu.Unlock()
	if wtPath == "" {
		handles := make([]*redisWakeHandle, 0, len(sm.wakeWatchers))
		for _, h := range sm.wakeWatchers {
			handles = append(handles, h)
		}
		sm.wakeWatchers = map[string]*redisWakeHandle{}
		sm.wakeWorktrees = map[string]map[string]wakeBinding{}
		for _, h := range handles {
			h.cancel()
		}
		for _, h := range handles {
			select {
			case <-h.done:
			case <-time.After(5 * time.Second):
				slog.Warn("services: redis wake watcher did not stop")
			}
		}
		return
	}
	bindings := sm.wakeWorktrees[wtPath]
	delete(sm.wakeWorktrees, wtPath)
	for _, id := range slices.Sorted(maps.Keys(bindings)) {
		sm.removeWakeBindingLocked(bindings[id])
	}
}
