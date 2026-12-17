package redis_wake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/stubbedev/treeman/internal/config"
	treemanredis "github.com/stubbedev/treeman/internal/db/redis"
)

const (
	minBackoff    = time.Second
	maxBackoff    = 30 * time.Second
	eventDebounce = time.Second
)

// Subscription is one Redis keyspace pattern watcher registration.
type Subscription struct {
	ID      string
	DB      int
	Pattern string
	OnEvent func()
	OnError func(error)
}

func (s Subscription) channelPattern() string {
	return fmt.Sprintf("__keyspace@%d__:%s", s.DB, s.Pattern)
}

type watcherEntry struct {
	sub  Subscription
	full string
}

// Watcher subscribes to Redis keyspace notifications for a set of
// (db, keys-pattern) subscriptions over one connection.
type Watcher struct {
	conn    config.RedisConn
	onError func(error)

	mu      sync.Mutex
	subs    map[string]watcherEntry
	last    map[string]time.Time
	changed chan struct{}
}

// NewWatcher builds a watcher for conn. Nothing connects until Run
// starts with at least one subscription.
func NewWatcher(conn config.RedisConn, onError func(error)) *Watcher {
	return &Watcher{
		conn:    conn,
		onError: onError,
		subs:    map[string]watcherEntry{},
		last:    map[string]time.Time{},
		changed: make(chan struct{}, 1),
	}
}

// Add registers sub, replacing any subscription with the same id.
func (w *Watcher) Add(sub Subscription) {
	full := sub.channelPattern()
	w.mu.Lock()
	w.subs[sub.ID] = watcherEntry{sub: sub, full: full}
	w.mu.Unlock()
	w.signal()
}

// Remove drops the subscription with id.
func (w *Watcher) Remove(id string) {
	w.mu.Lock()
	delete(w.subs, id)
	delete(w.last, id)
	w.mu.Unlock()
	w.signal()
}

func (w *Watcher) signal() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (w *Watcher) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.subs)
}

func (w *Watcher) desiredPatterns() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	seen := map[string]struct{}{}
	for _, e := range w.subs {
		seen[e.full] = struct{}{}
	}
	return slices.Sorted(maps.Keys(seen))
}

// Run maintains the subscription connection until ctx ends. It
// reconnects with exponential backoff from 1s to 30s, calls OnEvent
// once per subscription after a reconnect, and disables itself when
// Redis refuses CONFIG.
func (w *Watcher) Run(ctx context.Context) {
	backoff := minBackoff
	everConnected := false
	for {
		if ctx.Err() != nil {
			return
		}
		if w.count() == 0 {
			if !waitChange(ctx, w.changed) {
				return
			}
			continue
		}
		disabled, connected, err := w.connectAndServe(ctx, everConnected)
		if ctx.Err() != nil {
			return
		}
		if disabled {
			<-ctx.Done()
			return
		}
		if connected {
			everConnected = true
			backoff = minBackoff
		}
		if err == nil {
			continue
		}
		if err != nil {
			if !waitBackoff(ctx, backoff) {
				return
			}
		}
		if !connected {
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

func waitChange(ctx context.Context, changed <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case <-changed:
		return true
	}
}

func waitBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *Watcher) connectAndServe(ctx context.Context, fireOnReconnect bool) (disabled, connected bool, err error) {
	driver, err := treemanredis.Connect(ctx, w.conn)
	if err != nil {
		return false, false, fmt.Errorf("connect redis wake subscriber: %w", err)
	}
	defer func() { _ = driver.Close() }()
	client := driver.Client()
	refused, cfgErr := ensureKeyspaceNotifications(ctx, client)
	if cfgErr != nil {
		if refused {
			w.reportDisabled(cfgErr)
			return true, false, nil
		}
		return false, false, cfgErr
	}
	patterns := w.desiredPatterns()
	if len(patterns) == 0 {
		return false, false, nil
	}
	pubsub := client.PSubscribe(ctx)
	if err := pubsub.PSubscribe(ctx, patterns...); err != nil {
		_ = pubsub.Close()
		return false, false, fmt.Errorf("psubscribe redis keyspace patterns: %w", err)
	}
	if fireOnReconnect {
		w.fireAll()
	}
	subscribed := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		subscribed[p] = true
	}
	err = w.serve(ctx, pubsub, subscribed)
	return false, true, err
}

func ensureKeyspaceNotifications(ctx context.Context, client *goredis.Client) (refused bool, err error) {
	current, err := client.ConfigGet(ctx, "notify-keyspace-events").Result()
	if err != nil {
		if isConfigRefused(err) {
			desired := mergeNotificationFlags("")
			return true, refusedConfigError(desired, err)
		}
		return false, fmt.Errorf("read redis notify-keyspace-events: %w", err)
	}
	existing := current["notify-keyspace-events"]
	merged := mergeNotificationFlags(existing)
	if merged == "" {
		return false, nil
	}
	if err := client.ConfigSet(ctx, "notify-keyspace-events", merged).Err(); err != nil {
		if isConfigRefused(err) {
			return true, refusedConfigError(merged, err)
		}
		return false, fmt.Errorf("set redis notify-keyspace-events: %w", err)
	}
	return false, nil
}

func isConfigRefused(err error) bool {
	var redisErr goredis.Error
	return errors.As(err, &redisErr)
}

func refusedConfigError(setting string, err error) error {
	return fmt.Errorf(
		"redis wake disabled: the server refuses CONFIG; apply notify-keyspace-events %s to the Redis server (CONFIG SET notify-keyspace-events %s): %w",
		setting,
		setting,
		err,
	)
}

func mergeNotificationFlags(current string) string {
	hasK := strings.ContainsRune(current, 'K')
	hasA := strings.ContainsRune(current, 'A')
	hasL := strings.ContainsRune(current, 'l')
	hasZ := strings.ContainsRune(current, 'z')
	var missing strings.Builder
	if !hasK {
		missing.WriteByte('K')
	}
	if !hasA && !hasL {
		missing.WriteByte('l')
	}
	if !hasA && !hasZ {
		missing.WriteByte('z')
	}
	if missing.Len() == 0 {
		return ""
	}
	return current + missing.String()
}

func (w *Watcher) reportDisabled(err error) {
	w.mu.Lock()
	subs := make([]Subscription, 0, len(w.subs))
	for _, e := range w.subs {
		subs = append(subs, e.sub)
	}
	w.mu.Unlock()
	for _, sub := range subs {
		w.report(sub, err)
	}
}

func (w *Watcher) report(sub Subscription, err error) {
	if sub.OnError != nil {
		sub.OnError(err)
		return
	}
	if w.onError != nil {
		w.onError(err)
	}
}

func (w *Watcher) fireAll() {
	w.mu.Lock()
	ids := make([]string, 0, len(w.subs))
	for id := range w.subs {
		ids = append(ids, id)
	}
	w.mu.Unlock()
	for _, id := range ids {
		w.fire(id, true)
	}
}

func (w *Watcher) dispatch(pattern string) {
	w.mu.Lock()
	var ids []string
	for id, e := range w.subs {
		if e.full == pattern {
			ids = append(ids, id)
		}
	}
	w.mu.Unlock()
	for _, id := range ids {
		w.fire(id, false)
	}
}

func (w *Watcher) fire(id string, force bool) {
	now := time.Now()
	w.mu.Lock()
	e, ok := w.subs[id]
	if !ok {
		w.mu.Unlock()
		return
	}
	if !force {
		if last, seen := w.last[id]; seen && now.Sub(last) < eventDebounce {
			w.mu.Unlock()
			return
		}
	}
	w.last[id] = now
	sub := e.sub
	w.mu.Unlock()
	if sub.OnEvent != nil {
		sub.OnEvent()
	}
}

func (w *Watcher) serve(ctx context.Context, pubsub *goredis.PubSub, subscribed map[string]bool) error {
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() { _ = pubsub.Close() }()

	type received struct {
		msg *goredis.Message
		err error
	}
	results := make(chan received, 1)
	go func() {
		for {
			msg, err := pubsub.ReceiveMessage(readCtx)
			select {
			case results <- received{msg: msg, err: err}:
			case <-readCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-w.changed:
			if err := w.syncPatterns(ctx, pubsub, subscribed); err != nil {
				return err
			}
			if w.count() == 0 {
				return nil
			}
		case r := <-results:
			if r.err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("receive redis keyspace notification: %w", r.err)
			}
			if r.msg != nil && r.msg.Pattern != "" {
				w.dispatch(r.msg.Pattern)
			}
		}
	}
}

func (w *Watcher) syncPatterns(ctx context.Context, pubsub *goredis.PubSub, subscribed map[string]bool) error {
	want := w.desiredPatterns()
	wantSet := make(map[string]bool, len(want))
	for _, p := range want {
		wantSet[p] = true
	}
	var add, remove []string
	for _, p := range want {
		if !subscribed[p] {
			add = append(add, p)
		}
	}
	for p := range subscribed {
		if !wantSet[p] {
			remove = append(remove, p)
		}
	}
	slices.Sort(add)
	slices.Sort(remove)
	if len(add) > 0 {
		if err := pubsub.PSubscribe(ctx, add...); err != nil {
			return fmt.Errorf("psubscribe added redis keyspace patterns: %w", err)
		}
		for _, p := range add {
			subscribed[p] = true
		}
	}
	if len(remove) > 0 {
		if err := pubsub.PUnsubscribe(ctx, remove...); err != nil {
			return fmt.Errorf("punsubscribe removed redis keyspace patterns: %w", err)
		}
		for _, p := range remove {
			delete(subscribed, p)
		}
	}
	return nil
}
