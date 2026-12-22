//go:build !linux

package service

func lockStagingDir(_ string) (func(), bool) {
	return func() {}, false
}

func isStagingDirInUseByProc(_ string) bool {
	return false
}
