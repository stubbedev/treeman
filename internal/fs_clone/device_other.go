//go:build !unix

package fs_clone

import "os"

func deviceOf(os.FileInfo) (uint64, bool) {
	return 0, false
}
