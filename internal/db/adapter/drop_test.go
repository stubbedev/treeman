package adapter

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDropEachRunsAtMostLimitDropsAtOnce(t *testing.T) {
	const limit = 3
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
	var running, peak atomic.Int32
	started := make(chan struct{}, len(names))
	gate := make(chan struct{})
	done := make(chan []string)
	go func() {
		dropped, err := DropEach(t.Context(), names, limit, Ungated, func(context.Context, string) error {
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			started <- struct{}{}
			<-gate
			running.Add(-1)
			return nil
		})
		if err != nil {
			t.Errorf("DropEach: %v", err)
		}
		done <- dropped
	}()
	for range limit {
		<-started
	}
	select {
	case <-started:
		t.Fatalf("a drop beyond the limit of %d started", limit)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate)
	if dropped := <-done; !slices.Equal(dropped, names) {
		t.Errorf("dropped = %v, want every name in input order", dropped)
	}
	if p := peak.Load(); p != limit {
		t.Errorf("peak concurrency = %d, want %d", p, limit)
	}
}

func TestDropEachKeepsGoingPastAFailedNameAndNamesIt(t *testing.T) {
	names := []string{"a", "b", "c"}
	dropped, err := DropEach(t.Context(), names, 2, Ungated, func(_ context.Context, n string) error {
		if n == "b" {
			return errors.New("lock wait timeout")
		}
		return nil
	})
	if !slices.Equal(dropped, []string{"a", "c"}) {
		t.Errorf("dropped = %v, want the names that did not fail", dropped)
	}
	if err == nil || !strings.Contains(err.Error(), "drop b") || !strings.Contains(err.Error(), "lock wait timeout") {
		t.Errorf("err = %v, want the failure naming b", err)
	}
}

func TestDropEachAdmitsEveryDropAndReleasesItAfterwards(t *testing.T) {
	var mu sync.Mutex
	held := 0
	var admitted, released atomic.Int32
	admit := func(context.Context) (func(), error) {
		mu.Lock()
		held++
		mu.Unlock()
		admitted.Add(1)
		return func() {
			mu.Lock()
			held--
			mu.Unlock()
			released.Add(1)
		}, nil
	}
	_, err := DropEach(t.Context(), []string{"a", "b"}, 2, admit, func(context.Context, string) error {
		mu.Lock()
		defer mu.Unlock()
		if held == 0 {
			t.Error("a drop ran without an admission")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if admitted.Load() != 2 || released.Load() != 2 {
		t.Errorf("admitted %d, released %d; want both 2", admitted.Load(), released.Load())
	}
}

func TestDropEachDoesNotDropWhatTheGateRefuses(t *testing.T) {
	refused := errors.New("slot wait cancelled")
	ran := false
	dropped, err := DropEach(t.Context(), []string{"a"}, 1,
		func(context.Context) (func(), error) { return nil, refused },
		func(context.Context, string) error { ran = true; return nil })
	if ran || len(dropped) != 0 || !errors.Is(err, refused) {
		t.Errorf("ran=%v dropped=%v err=%v; a refused admission must not drop", ran, dropped, err)
	}
}

func TestDropGroupsDropsAGroupInOrderUnderOneAdmissionAndGroupsInParallel(t *testing.T) {
	groups := [][]string{{"a1", "a2", "a3"}, {"b1", "b2"}}
	var mu sync.Mutex
	var order []string
	var admitted atomic.Int32
	bothIn := make(chan struct{})
	admit := func(context.Context) (func(), error) {
		if int(admitted.Add(1)) == len(groups) {
			close(bothIn)
		}
		<-bothIn
		return func() {}, nil
	}
	dropped, err := DropGroups(t.Context(), groups, 4, admit, func(_ context.Context, n string) error {
		mu.Lock()
		order = append(order, n)
		mu.Unlock()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a1", "a2", "a3", "b1", "b2"}; !slices.Equal(dropped, want) {
		t.Errorf("dropped = %v, want %v", dropped, want)
	}
	if int(admitted.Load()) != len(groups) {
		t.Errorf("admissions = %d, want one per group", admitted.Load())
	}
	for _, g := range groups {
		var seen []string
		for _, n := range order {
			if slices.Contains(g, n) {
				seen = append(seen, n)
			}
		}
		if !slices.Equal(seen, g) {
			t.Errorf("group %v dropped as %v, want in order", g, seen)
		}
	}
}

func TestDropGroupsKeepsDroppingAGroupPastAFailedName(t *testing.T) {
	dropped, err := DropGroups(t.Context(), [][]string{{"a", "b", "c"}}, 1, Ungated, func(_ context.Context, n string) error {
		if n == "b" {
			return errors.New("lock wait timeout")
		}
		return nil
	})
	if !slices.Equal(dropped, []string{"a", "c"}) {
		t.Errorf("dropped = %v, want the names that did not fail", dropped)
	}
	if err == nil || !strings.Contains(err.Error(), "drop b") {
		t.Errorf("err = %v, want the failure naming b", err)
	}
}

func TestDropGroupsDropsNoneOfARefusedGroup(t *testing.T) {
	refused := errors.New("slot wait cancelled")
	dropped, err := DropGroups(t.Context(), [][]string{{"a", "b"}}, 1,
		func(context.Context) (func(), error) { return nil, refused },
		func(context.Context, string) error { t.Error("dropped a refused group"); return nil })
	if len(dropped) != 0 || !errors.Is(err, refused) || !strings.Contains(err.Error(), "drop a") ||
		!strings.Contains(err.Error(), "drop b") {
		t.Errorf("dropped=%v err=%v; want both names refused", dropped, err)
	}
}
