//go:build !linux && !darwin

package fs_clone

func probeClone(_, _ string) bool {
	return false
}
