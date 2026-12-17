//go:build linux

package proc_group

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// StartTime returns the kernel's start-time token for pid: field 22 of
// /proc/<pid>/stat, in clock ticks since boot. Comparing it with a
// recorded token tells a living process from one that reused the pid.
func StartTime(pid int) (uint64, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("read the start time of pid %d: invalid pid", pid)
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
	}
	return parseProcStatStartTime(string(raw), pid)
}

// parseProcStatStartTime extracts field 22 from a /proc/<pid>/stat
// line. The command name in field 2 is parenthesised and may contain
// spaces or parentheses, so fields are counted from the last ')'.
func parseProcStatStartTime(stat string, pid int) (uint64, error) {
	_, tail, ok := strings.CutLast(stat, ")")
	if !ok {
		return 0, fmt.Errorf("parse /proc/%d/stat: no closing ')' in command name", pid)
	}
	fields := strings.Fields(tail)
	const startTimeIndex = 22 - 3
	if len(fields) <= startTimeIndex {
		return 0, fmt.Errorf("parse /proc/%d/stat: %d fields after the command name, need at least %d", pid, len(fields), startTimeIndex+1)
	}
	value, err := strconv.ParseUint(fields[startTimeIndex], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse /proc/%d/stat start time %q: %w", pid, fields[startTimeIndex], err)
	}
	return value, nil
}
