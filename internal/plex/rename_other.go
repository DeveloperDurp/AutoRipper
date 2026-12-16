//go:build !linux

package plex

import (
	"os"
	"syscall"
)

const atFDCWD = -100

func linkAt(_ int, _ string, _ int, _ string) error {
	return syscall.ENOSYS
}

func renameAtNoReplace(_ int, _ string, _ int, _ string) error {
	return syscall.ENOSYS
}

func openAtExclusive(_ int, _ string) (*os.File, error) {
	return nil, syscall.ENOSYS
}

func unlinkAt(_ int, _ string) error {
	return syscall.ENOSYS
}
