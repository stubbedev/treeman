package redis_wake

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/fake_server"
)

type fakeConn struct {
	conn     net.Conn
	mu       sync.Mutex
	patterns map[string]struct{}
}

func (c *fakeConn) write(frame string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.WriteString(c.conn, frame)
}

type fakeRedis struct {
	configValue  string
	configGetErr string
	configSetErr string

	mu             sync.Mutex
	accepted       int
	configGets     int
	configSet      []string
	conns          map[*fakeConn]struct{}
	pubsubs        map[*fakeConn]struct{}
	subscribeCalls int
}

func newFakeRedis() *fakeRedis {
	return &fakeRedis{
		conns:   map[*fakeConn]struct{}{},
		pubsubs: map[*fakeConn]struct{}{},
	}
}

func (fr *fakeRedis) handle(nc net.Conn) {
	fc := &fakeConn{conn: nc, patterns: map[string]struct{}{}}
	fr.mu.Lock()
	fr.accepted++
	fr.conns[fc] = struct{}{}
	fr.mu.Unlock()
	defer func() {
		fr.mu.Lock()
		delete(fr.conns, fc)
		delete(fr.pubsubs, fc)
		fr.mu.Unlock()
		_ = nc.Close()
	}()
	r := bufio.NewReader(nc)
	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "PING":
			fc.write("+PONG\r\n")
		case "HELLO":
			fc.write("-ERR unknown command 'HELLO'\r\n")
		case "CLIENT":
			fc.write("+OK\r\n")
		case "SELECT":
			fc.write("+OK\r\n")
		case "CONFIG":
			fr.handleConfig(fc, args)
		case "PSUBSCRIBE":
			fc.mu.Lock()
			for _, p := range args[1:] {
				fc.patterns[p] = struct{}{}
			}
			count := len(fc.patterns)
			fc.mu.Unlock()
			fr.mu.Lock()
			fr.pubsubs[fc] = struct{}{}
			fr.subscribeCalls++
			fr.mu.Unlock()
			for i, p := range args[1:] {
				fc.write(psubscribeReply("psubscribe", p, count-i))
			}
		case "PUNSUBSCRIBE":
			fc.mu.Lock()
			for _, p := range args[1:] {
				delete(fc.patterns, p)
			}
			count := len(fc.patterns)
			fc.mu.Unlock()
			for _, p := range args[1:] {
				fc.write(psubscribeReply("punsubscribe", p, count))
			}
		default:
			fc.write("+OK\r\n")
		}
	}
}

func (fr *fakeRedis) handleConfig(fc *fakeConn, args []string) {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	sub := ""
	if len(args) > 1 {
		sub = strings.ToUpper(args[1])
	}
	switch sub {
	case "GET":
		fr.configGets++
		if fr.configGetErr != "" {
			fc.write("-" + fr.configGetErr + "\r\n")
			return
		}
		value := fr.configValue
		fc.write(fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n",
			len("notify-keyspace-events"), "notify-keyspace-events", len(value), value))
	case "SET":
		if fr.configSetErr != "" {
			fc.write("-" + fr.configSetErr + "\r\n")
			return
		}
		if len(args) >= 4 {
			fr.configSet = append(fr.configSet, args[3])
		}
		fc.write("+OK\r\n")
	default:
		fc.write("+OK\r\n")
	}
}

func psubscribeReply(kind, pattern string, count int) string {
	return fmt.Sprintf("*3\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n:%d\r\n",
		len(kind), kind, len(pattern), pattern, count)
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, nil
	}
	if line[0] != '*' {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for range n {
		head, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		head = strings.TrimRight(head, "\r\n")
		if len(head) == 0 || head[0] != '$' {
			return nil, fmt.Errorf("bad bulk header %q", head)
		}
		l, err := strconv.Atoi(head[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, l)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		if _, err := r.ReadString('\n'); err != nil {
			return nil, err
		}
		out = append(out, string(buf))
	}
	return out, nil
}

func (fr *fakeRedis) push(pattern, channel string) {
	frame := fmt.Sprintf("*4\r\n$8\r\npmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n$1\r\n1\r\n",
		len(pattern), pattern, len(channel), channel)
	fr.mu.Lock()
	targets := make([]*fakeConn, 0, len(fr.pubsubs))
	for c := range fr.pubsubs {
		targets = append(targets, c)
	}
	fr.mu.Unlock()
	for _, c := range targets {
		c.mu.Lock()
		_, ok := c.patterns[pattern]
		c.mu.Unlock()
		if ok {
			c.write(frame)
		}
	}
}

func (fr *fakeRedis) closePubsubConns() {
	fr.mu.Lock()
	targets := make([]*fakeConn, 0, len(fr.pubsubs))
	for c := range fr.pubsubs {
		targets = append(targets, c)
	}
	fr.mu.Unlock()
	for _, c := range targets {
		_ = c.conn.Close()
	}
}

func (fr *fakeRedis) waitSubscribed(t *testing.T, count int) {
	t.Helper()
	waitFor(t, "the watcher to subscribe", func() bool {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		for c := range fr.pubsubs {
			c.mu.Lock()
			n := len(c.patterns)
			c.mu.Unlock()
			if n >= count {
				return true
			}
		}
		return false
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fakeRedisURL(t *testing.T, fr *fakeRedis) config.RedisConn {
	t.Helper()
	host, port := fake_server.Start(t, fr.handle)
	return config.RedisConn{URL: fmt.Sprintf("redis://%s/0?protocol=2&max_retries=-1", net.JoinHostPort(host, strconv.Itoa(int(port))))}
}

func TestWatcherAppliesConfigAndDebouncesEvents(t *testing.T) {
	fr := newFakeRedis()
	fr.configValue = "gxE"
	conn := fakeRedisURL(t, fr)
	var count atomic.Int32
	w := NewWatcher(conn, nil)
	w.Add(Subscription{
		ID:      "queue",
		DB:      3,
		Pattern: "app-*:queues:*",
		OnEvent: func() { count.Add(1) },
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	pattern := "__keyspace@3__:app-*:queues:*"
	fr.waitSubscribed(t, 1)
	fr.mu.Lock()
	sets := append([]string(nil), fr.configSet...)
	fr.mu.Unlock()
	if len(sets) != 1 || sets[0] != "gxEKlz" {
		t.Fatalf("CONFIG SET values = %v; want [gxEKlz]", sets)
	}
	fr.push(pattern, "__keyspace@3__:app-x:queues:default")
	fr.push(pattern, "__keyspace@3__:app-x:queues:default")
	waitFor(t, "the first event", func() bool { return count.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if got := count.Load(); got != 1 {
		t.Fatalf("events within one second = %d; want 1", got)
	}
	time.Sleep(1000 * time.Millisecond)
	fr.push(pattern, "__keyspace@3__:app-x:queues:default")
	waitFor(t, "the event after the debounce window", func() bool { return count.Load() == 2 })
}

func TestWatcherSkipsConfigSetWhenFlagsAlreadyPresent(t *testing.T) {
	fr := newFakeRedis()
	fr.configValue = "KEA"
	conn := fakeRedisURL(t, fr)
	w := NewWatcher(conn, nil)
	w.Add(Subscription{ID: "queue", DB: 0, Pattern: "app-*"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	fr.waitSubscribed(t, 1)
	fr.mu.Lock()
	sets := len(fr.configSet)
	fr.mu.Unlock()
	if sets != 0 {
		t.Fatalf("CONFIG SET called %d times for KEA; want 0", sets)
	}
}

func TestWatcherReconnectFiresEverySubscriptionOnce(t *testing.T) {
	fr := newFakeRedis()
	fr.configValue = "Klz"
	conn := fakeRedisURL(t, fr)
	var count atomic.Int32
	w := NewWatcher(conn, nil)
	w.Add(Subscription{ID: "a", DB: 1, Pattern: "app-a:*", OnEvent: func() { count.Add(1) }})
	w.Add(Subscription{ID: "b", DB: 1, Pattern: "app-b:*", OnEvent: func() { count.Add(1) }})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	fr.waitSubscribed(t, 2)
	fr.closePubsubConns()
	waitFor(t, "the reconnect synthetic events", func() bool { return count.Load() == 2 })
	time.Sleep(200 * time.Millisecond)
	if got := count.Load(); got != 2 {
		t.Fatalf("events after reconnect = %d; want 2", got)
	}
	fr.mu.Lock()
	calls := fr.subscribeCalls
	fr.mu.Unlock()
	if calls < 2 {
		t.Fatalf("PSUBSCRIBE calls = %d; want at least 2 after reconnect", calls)
	}
}

func TestWatcherConfigRefusedReportsOnceAndDoesNotRetry(t *testing.T) {
	fr := newFakeRedis()
	fr.configGetErr = "ERR unknown command 'CONFIG'"
	conn := fakeRedisURL(t, fr)
	errs := make(chan error, 4)
	w := NewWatcher(conn, nil)
	w.Add(Subscription{
		ID:      "queue",
		DB:      6,
		Pattern: "app-*:queues:*",
		OnError: func(err error) { errs <- err },
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	var got error
	select {
	case got = <-errs:
	case <-time.After(5 * time.Second):
		t.Fatal("no error reported for refused CONFIG")
	}
	if !strings.Contains(got.Error(), "notify-keyspace-events Klz") {
		t.Fatalf("error = %v; want the exact notify-keyspace-events setting", got)
	}
	time.Sleep(1500 * time.Millisecond)
	select {
	case extra := <-errs:
		t.Fatalf("second error after refusal: %v", extra)
	default:
	}
	fr.mu.Lock()
	gets := fr.configGets
	fr.mu.Unlock()
	if gets != 1 {
		t.Fatalf("CONFIG GET calls = %d; want 1 with no retries", gets)
	}
}

func TestWatcherConfigSetRefusedReportsTheUnionSetting(t *testing.T) {
	fr := newFakeRedis()
	fr.configValue = "E"
	fr.configSetErr = "NOPERM this user has no permissions to run the 'config|set' command"
	conn := fakeRedisURL(t, fr)
	errs := make(chan error, 4)
	w := NewWatcher(conn, nil)
	w.Add(Subscription{ID: "queue", DB: 1, Pattern: "app-*", OnError: func(err error) { errs <- err }})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	select {
	case got := <-errs:
		if !strings.Contains(got.Error(), "notify-keyspace-events EKlz") {
			t.Fatalf("error = %v; want notify-keyspace-events EKlz", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no error reported for refused CONFIG SET")
	}
}

func TestWatcherOpensNoConnectionWithoutSubscriptions(t *testing.T) {
	fr := newFakeRedis()
	conn := fakeRedisURL(t, fr)
	w := NewWatcher(conn, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	time.Sleep(150 * time.Millisecond)
	fr.mu.Lock()
	accepted := fr.accepted
	fr.mu.Unlock()
	if accepted != 0 {
		t.Fatalf("accepted %d connections with no subscriptions; want 0", accepted)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func TestWatcherSyncsAddedAndRemovedSubscriptions(t *testing.T) {
	fr := newFakeRedis()
	fr.configValue = "Klz"
	conn := fakeRedisURL(t, fr)
	w := NewWatcher(conn, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	w.Add(Subscription{ID: "a", DB: 1, Pattern: "app-a:*"})
	fr.waitSubscribed(t, 1)
	w.Remove("a")
	waitFor(t, "the last subscription to close its connection", func() bool {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		return len(fr.pubsubs) == 0
	})
	w.Add(Subscription{ID: "b", DB: 2, Pattern: "app-b:*"})
	fr.waitSubscribed(t, 1)
}

func TestWatcherAddReplacesSameID(t *testing.T) {
	fr := newFakeRedis()
	fr.configValue = "Klz"
	conn := fakeRedisURL(t, fr)
	w := NewWatcher(conn, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	w.Add(Subscription{ID: "a", DB: 1, Pattern: "app-a:*"})
	fr.waitSubscribed(t, 1)
	w.Add(Subscription{ID: "a", DB: 1, Pattern: "app-b:*"})
	waitFor(t, "the replacement pattern to subscribe", func() bool {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		for c := range fr.pubsubs {
			c.mu.Lock()
			_, old := c.patterns["__keyspace@1__:app-a:*"]
			_, next := c.patterns["__keyspace@1__:app-b:*"]
			c.mu.Unlock()
			if !old && next {
				return true
			}
		}
		return false
	})
}
