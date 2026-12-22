//go:build !linux

package service

import (
	"os"
	"path/filepath"
	"strings"
)

func lockStagingDir(_ string) (func(), stagingIdentity, bool, error) {
	return func() {}, stagingIdentity{}, false, nil
}

func isOwnedByService(_, _ os.FileInfo) bool {
	return true
}

func isPlatformNonTransientCleanupErr(_ error) bool {
	return false
}

func removeStagingDirOnce(path string, _ stagingIdentity) error {
	clean := filepath.Clean(path)
	base := filepath.Base(clean)
	if !stagingDirNameRe.MatchString(base) || strings.ContainsRune(base, filepath.Separator) {
		return &os.PathError{Op: "remove", Path: path, Err: errInvalidStagingDir}
	}
	info, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return &os.PathError{Op: "remove", Path: path, Err: errNonDirStagingPath}
	}
	if err := os.RemoveAll(clean); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func isStagingDirInUseByProc(_ string) bool {
	return false
}
