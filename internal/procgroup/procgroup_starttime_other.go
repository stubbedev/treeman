//go:build !linux && !darwin

package procgroup

import (
	"errors"
	"fmt"
	"runtime"
)

func StartTime(pid int) (uint64, error) {
	return 0, fmt.Errorf("read the start time of pid %d on %s: %w", pid, runtime.GOOS, errors.ErrUnsupported)
}
