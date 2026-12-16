//go:build !unix

package detach

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
)

func NewSession(*exec.Cmd) error {
	return fmt.Errorf("start a process in its own session on %s: %w", runtime.GOOS, errors.ErrUnsupported)
}
