//go:build !linux && !darwin

package fsclone

func probeClone(_, _ string) bool {
	return false
}
