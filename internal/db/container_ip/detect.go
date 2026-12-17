// detect.go — answers "are we running inside a container?" and
// "is the container engine actually usable from here?".
package container_ip

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
)

var (
	insideOnce   sync.Once
	insideResult bool

	engineOnce sync.Map // map[engine]bool
)

// InsideContainer returns true when treeman itself is running
// inside a container (devcontainer, plain docker, podman, etc.).
// Result is cached for the process lifetime.
//
// Detection probes the standard markers in order of reliability:
//   - /.dockerenv (docker / nerdctl / finch)
//   - /run/.containerenv (podman)
//   - REMOTE_CONTAINERS=true (VS Code devcontainer feature)
//   - DEVCONTAINER=true (devcontainer.json env injection)
//   - /proc/1/cgroup contains "docker"/"containerd"/"libpod"
func InsideContainer() bool {
	insideOnce.Do(func() {
		insideResult = detectInsideContainer()
	})
	return insideResult
}

func detectInsideContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	if os.Getenv("REMOTE_CONTAINERS") == "true" || os.Getenv("DEVCONTAINER") == "true" {
		return true
	}
	if b, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		s := string(b)
		for _, m := range []string{"docker", "containerd", "libpod", "kubepods"} {
			if strings.Contains(s, m) {
				return true
			}
		}
	}
	return false
}

// engineSocketReachable returns true when the configured engine
// binary exists and `<engine> info` succeeds — meaning the engine
// socket (or remote API) is wired up. Result is cached.
//
// Used to gate inspect-based lookups so a devcontainer with no
// docker socket mounted doesn't spend 30s timing out per
// connection attempt.
func engineSocketReachable(ctx context.Context, engine string) bool {
	if v, ok := engineOnce.Load(engine); ok {
		cached, _ := v.(bool)
		return cached
	}
	ok := func() bool {
		if _, err := exec.LookPath(engine); err != nil {
			return false
		}
		// `info` is cheap and proves the daemon socket answers.
		// Output discarded — exit code is the signal.
		return exec.CommandContext(ctx, engine, "info", "--format", "ok").Run() == nil
	}()
	engineOnce.Store(engine, ok)
	return ok
}

var endpointOnce sync.Map // map[engine]string

// remoteEndpointHost returns the non-local host of the engine daemon
// endpoint, or "" when treeman talks to a local daemon (unix socket,
// Windows named pipe, loopback tcp) — the same distinction #86 draws
// for published ports: on a remote DOCKER_HOST the port is published
// THERE, not on treeman's machine.
//
// Resolution: $DOCKER_HOST, else the current docker context's
// endpoint via `<engine> context inspect`. Result is cached per
// engine — the context doesn't change mid-process.
func remoteEndpointHost(ctx context.Context, engine string) string {
	if v, ok := endpointOnce.Load(engine); ok {
		host, _ := v.(string)
		return host
	}
	ep := os.Getenv("DOCKER_HOST")
	if ep == "" {
		if out, err := exec.CommandContext(ctx, engine, "context", "inspect", "--format", "{{.DockerEndpoint}}").Output(); err == nil {
			ep = strings.TrimSpace(string(out))
		}
	}
	host := hostFromEndpoint(ep)
	endpointOnce.Store(engine, host)
	return host
}

// hostFromEndpoint extracts the remote host from a docker endpoint
// string, or "" for local endpoints. Handles tcp/ssh/http(s) schemes
// (with optional userinfo), unix/npipe as local, and garbage as
// local — an unparseable endpoint must not redirect traffic.
func hostFromEndpoint(ep string) string {
	ep = strings.TrimSpace(ep)
	if ep == "" || strings.HasPrefix(ep, "unix://") || strings.HasPrefix(ep, "npipe://") {
		return ""
	}
	scheme, rest, ok := strings.Cut(ep, "://")
	if !ok {
		return ""
	}
	switch scheme {
	case "tcp", "ssh", "http", "https":
	default:
		return ""
	}
	// Drop userinfo (ssh://user@host, tcp://user:pass@host:port).
	if _, tail, found := strings.Cut(rest, "@"); found {
		rest = tail
	}
	host, _, err := net.SplitHostPort(rest)
	if err != nil {
		host = rest
	}
	if host == "" || host == "127.0.0.1" || host == "localhost" || host == "::1" {
		return ""
	}
	return host
}
