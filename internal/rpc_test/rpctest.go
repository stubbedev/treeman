package rpc_test

import (
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/stubbedev/treeman/internal/test_socket"
	"github.com/stubbedev/treeman/pkg/rpc"
)

type RecordingDaemon struct {
	reply rpc.Response
	mu    sync.Mutex
	reqs  []rpc.Request
	errs  []error
}

func (d *RecordingDaemon) Requests() []rpc.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]rpc.Request(nil), d.reqs...)
}

func (d *RecordingDaemon) QueuedTasks() []rpc.Task {
	var tasks []rpc.Task
	for _, req := range d.Requests() {
		if req.RunPlan == nil {
			continue
		}
		for _, lane := range req.RunPlan.Groups {
			tasks = append(tasks, lane...)
		}
	}
	return tasks
}

func Serve(t *testing.T) *RecordingDaemon {
	t.Helper()
	return ServeReplying(t, rpc.Response{Kind: rpc.KindPlanQueued})
}

func ServeReplying(t *testing.T, reply rpc.Response) *RecordingDaemon {
	t.Helper()
	sock := test_socket.Path(t, "d.sock")
	t.Setenv(rpc.SocketEnv, sock)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	d := &RecordingDaemon{reply: reply}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			d.answer(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, err := range d.errs {
			t.Errorf("fake daemon: %v", err)
		}
	})
	return d
}

func (d *RecordingDaemon) answer(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	var req rpc.Request
	err := json.NewDecoder(conn).Decode(&req)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.errs = append(d.errs, fmt.Errorf("decode a request: %w", err))
		return
	}
	d.reqs = append(d.reqs, req)
	if err := json.NewEncoder(conn).Encode(d.reply); err != nil {
		d.errs = append(d.errs, fmt.Errorf("answer %s: %w", req.Method, err))
	}
}
