//go:build unix

package ephemeral

import (
	"fmt"
	"os"
	"syscall"
)

func owner(path string) (uid, gid int, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, 0, fmt.Errorf("read the owner of %s: %w", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("read the owner of %s: no unix stat", path)
	}
	return int(st.Uid), int(st.Gid), nil
}
