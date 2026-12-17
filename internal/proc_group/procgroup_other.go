//go:build !unix

package proc_group

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
)

func Signal(pgid int, sig syscall.Signal) error {
	return fmt.Errorf("send %s to process group %d on %s: %w", sig, pgid, runtime.GOOS, errors.ErrUnsupported)
}

func Alive(int) bool {
	return false
}

// ProcessGone reports whether err from a process probe means the
// process no longer exists.
func ProcessGone(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
