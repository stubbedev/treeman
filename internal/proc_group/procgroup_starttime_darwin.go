//go:build darwin

package proc_group

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// StartTime returns the kernel's start time token for pid, from
// sysctl kern.proc.pid. Comparing it with a recorded token tells a
// living process from one that reused the pid.
func StartTime(pid int) (uint64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("read the start time of pid %d: invalid pid", pid)
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, fmt.Errorf("read the start time of pid %d: %w", pid, err)
	}
	if kp == nil {
		return 0, fmt.Errorf("read the start time of pid %d: empty sysctl result", pid)
	}
	tv := kp.Proc.P_starttime
	return uint64(tv.Sec)*1_000_000 + uint64(tv.Usec), nil
}
