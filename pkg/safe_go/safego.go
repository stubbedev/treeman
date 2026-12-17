// Package safe_go runs goroutines with panic recovery so a runtime
// error in one async task can't take down a long-lived process (the
// daemon, in particular). Every `go` in treeman that runs unattended
// work routes through here instead of a bare `go func()`.
package safe_go

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// Go runs fn in a new goroutine, recovering any panic and logging it
// with label + detail. label is a stable goroutine-role identifier in
// the project's colon-hierarchy convention (e.g. "watcher:fs",
// "plan:run"); detail is an optional disambiguator such as the
// worktree/repo path the goroutine acts on ("" when process-wide).
func Go(label, detail string, fn func()) {
	go func() {
		defer Recover(label, detail)
		fn()
	}()
}

// Recover is the deferred panic handler Go installs. Exported so a
// goroutine that must own its own `defer wg.Done()` ordering (e.g. a
// WaitGroup lane) can install recovery inline:
//
//	go func() { defer wg.Done(); defer safego.Recover(label, detail); ... }()
func Recover(label, detail string) {
	if r := recover(); r != nil {
		logPanic(label, detail, r)
	}
}

// Run calls fn on the current goroutine and turns a panic into an
// error, logged with its stack like Recover does. For work whose
// caller must learn that it failed: a recovered goroutine alone keeps
// the process alive but leaves the caller believing it succeeded.
func Run[T any](label, detail string, fn func() (T, error)) (v T, err error) {
	defer func() {
		if r := recover(); r != nil {
			logPanic(label, detail, r)
			err = fmt.Errorf("%s panicked: %v", label, r)
		}
	}()
	return fn()
}

func logPanic(label, detail string, r any) {
	// The stack is the whole point of the log line: recovery keeps the
	// daemon alive, so this record is the ONLY trace the panic leaves.
	// Without it a "assignment to entry in nil map" names no file, and
	// the only symptom downstream is whatever work the goroutine
	// silently stopped doing.
	slog.Error("goroutine panic", "label", label, "detail", detail,
		"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
}
