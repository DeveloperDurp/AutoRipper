//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

package makemkv

import (
	"os"
	"path/filepath"
	"syscall"
)

// Keep the lock file in place so all writers lock the same inode across renames.
func lockSettingsDir(dir string) (func(), error) {
	path := filepath.Join(dir, ".settings.conf.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
