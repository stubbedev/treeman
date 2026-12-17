//go:build linux

package fs_clone

import (
	"os"

	"golang.org/x/sys/unix"
)

// cloneFile attempts a kernel-side reflink (FICLONE) of src's data into
// dst — a constant-time copy-on-write clone on filesystems that support
// it (btrfs, XFS with reflink=1, bcachefs). Callers fall back to a
// byte-for-byte io.Copy when this returns an error (EOPNOTSUPP on ext4,
// EXDEV across filesystems), so failure here is expected and cheap.
func cloneFile(dst, src *os.File) error {
	return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd()))
}

func probeClone(srcDir, dstDir string) bool {
	src, err := os.CreateTemp(srcDir, ".treeman-clone-probe-*")
	if err != nil {
		return false
	}
	srcPath := src.Name()
	defer func() {
		_ = src.Close()
		_ = os.Remove(srcPath)
	}()
	if _, err := src.WriteString("treeman reflink probe"); err != nil {
		return false
	}
	dst, err := os.CreateTemp(dstDir, ".treeman-clone-probe-*")
	if err != nil {
		return false
	}
	dstPath := dst.Name()
	defer func() { _ = os.Remove(dstPath) }()
	if err := cloneFile(dst, src); err != nil {
		_ = dst.Close()
		return false
	}
	return dst.Close() == nil
}
