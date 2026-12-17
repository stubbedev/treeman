package services

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/stubbedev/treeman/internal/hooks"
)

// LogRoot is the directory holding every worktree's service logs and
// pidfiles.
func LogRoot() string {
	return filepath.Join(hooks.StateDir(), "treeman", "services")
}

// LogDir is the directory holding one worktree's service logs and
// pidfiles.
func LogDir(wtID int64) string {
	return filepath.Join(LogRoot(), strconv.FormatInt(wtID, 10))
}

// LogPath is the log file of one service of a worktree.
func LogPath(wtID int64, name string) string {
	return filepath.Join(LogDir(wtID), name+".log")
}

// TailLines returns the last n lines of the file at path. A trailing
// newline does not produce an extra empty line.
func TailLines(path string, n int) ([]string, error) {
	if n <= 0 {
		return []string{}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(b) == 0 {
		return []string{}, nil
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}
