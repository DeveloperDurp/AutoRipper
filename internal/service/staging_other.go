//go:build !linux

package service

import (
	"errors"
	"os"
)

func lockStagingDir(_ string) (func(), bool, error) {
	return func() {}, false, nil
}

func isOwnedByService(_, _ os.FileInfo) bool {
	return true
}

func isPlatformNonTransientCleanupErr(_ error) bool {
	return false
}

func removeStagingDirOnce(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("refusing to remove non-directory or symlink staging path")
	}
	if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func isStagingDirInUseByProc(_ string) bool {
	return false
}
