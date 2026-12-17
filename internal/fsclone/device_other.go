//go:build !unix

package fsclone

import "os"

func deviceOf(os.FileInfo) (uint64, bool) {
	return 0, false
}
