package tmux

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const listTimeout = time.Second

const paneFormat = "#{pane_pid} #{session_name}:#{window_index}.#{pane_index}"

type Pane struct {
	PID  int
	Name string
}

type Server struct{}

func (Server) ListPanes(ctx context.Context) ([]Pane, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "list-panes", "-a", "-F", paneFormat).Output()
	if err != nil {
		return nil, fmt.Errorf("list tmux panes: %w", err)
	}
	return parsePanes(string(out))
}

func parsePanes(out string) ([]Pane, error) {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	panes := make([]Pane, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}
		pidField, name, found := strings.Cut(line, " ")
		if !found || name == "" {
			return nil, fmt.Errorf("parse tmux pane %q: want %q", line, paneFormat)
		}
		pid, err := strconv.Atoi(pidField)
		if err != nil {
			return nil, fmt.Errorf("parse the pid of tmux pane %q: %w", line, err)
		}
		panes = append(panes, Pane{PID: pid, Name: name})
	}
	return panes, nil
}
