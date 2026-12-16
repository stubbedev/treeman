//go:build !unix

package procgroup

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
)

func Signal(pgid int, sig syscall.Signal) error {
	return fmt.Errorf("send %s to process group %d on %s: %w", sig, pgid, runtime.GOOS, errors.ErrUnsupported)
}

func Alive(int) bool {
	return false
}
