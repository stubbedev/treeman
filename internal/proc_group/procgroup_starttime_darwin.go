//go:build darwin

package proc_group

import (
	"encoding/binary"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// StartTime returns the kernel's start time token for pid, from
// sysctl kern.proc.pid. Comparing it with a recorded token tells a
// living process from one that reused the pid.
func StartTime(pid int) (uint64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("read the start time of pid %d: invalid pid", pid)
	}
	raw, err := unix.SysctlRaw("kern.proc.pid", pid)
	if err != nil {
		return 0, fmt.Errorf("read the start time of pid %d: %w", pid, err)
	}
	if len(raw) == 0 {
		return 0, fmt.Errorf("read the start time of pid %d: %w", pid, os.ErrNotExist)
	}
	if len(raw) < 12 {
		return 0, fmt.Errorf("read the start time of pid %d: short sysctl result (%d bytes)", pid, len(raw))
	}
	sec := int64(binary.LittleEndian.Uint64(raw[0:8]))
	usec := int32(binary.LittleEndian.Uint32(raw[8:12]))
	if sec < 0 || usec < 0 {
		return 0, fmt.Errorf("read the start time of pid %d: invalid timeval %d.%06d", pid, sec, usec)
	}
	return uint64(sec)*1_000_000 + uint64(usec), nil
}
