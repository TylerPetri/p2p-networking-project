//go:build !windows

package engine

import (
	"errors"
	"os"
)

func createIdentityTemp(dir string) (*os.File, error) {
	return os.CreateTemp(dir, ".identity-*")
}

func openIdentityFile(path string) (*os.File, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("engine: identity must be a private regular file (0600)")
	}
	return os.Open(path)
}
