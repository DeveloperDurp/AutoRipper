//go:build !linux

package service

import (
	"os"
	"path/filepath"
)

func lockStagingDir(_ string, _ bool) (func(), stagingIdentity, error) {
	return func() {}, stagingIdentity{}, nil
}

func isOwnedByService(_, _ os.FileInfo) bool { return true }

// Non-Linux removal uses Lstat instead of descriptor-relative identity checks.
func stagingIdentityFromFileInfo(os.FileInfo) (stagingIdentity, bool) { return stagingIdentity{}, true }

func isPlatformNonTransientCleanupErr(_ error) bool { return false }
func isStagingDirInUseByProc(_ string) bool         { return false }

func removeStagingDirOnce(path string, _ stagingIdentity) error {
	clean := filepath.Clean(path)
	if !stagingDirNameRe.MatchString(filepath.Base(clean)) {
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
	return os.RemoveAll(clean)
}
