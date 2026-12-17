//go:build !linux && !darwin

package proc_group

import (
	"errors"
	"fmt"
	"runtime"
)

func StartTime(pid int) (uint64, error) {
	return 0, fmt.Errorf("read the start time of pid %d on %s: %w", pid, runtime.GOOS, errors.ErrUnsupported)
}
