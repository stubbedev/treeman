//go:build !unix

package ephemeral

import "errors"

func owner(string) (int, int, error) {
	return 0, 0, errors.New("ephemeral mysql servers need a unix host")
}
