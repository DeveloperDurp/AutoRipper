//go:build linux

package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// lockStagingDir acquires a best-effort non-blocking exclusive flock on dirPath.
// Returns (unlock, busy). If another process holds an exclusive lock on dirPath,
// busy is true. If the filesystem does not support flock on directories, lock
// acquisition degrades gracefully and returns a no-op unlock with busy=false.
func lockStagingDir(dirPath string) (func(), bool) {
	f, err := os.Open(dirPath)
	if err != nil {
		return func() {}, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, true
		}
		return func() {}, false
	}
	var once sync.Once
	unlock := func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}
	return unlock, false
}

// isStagingDirInUseByProc reports whether any live makemkvcon or ffprobe process
// currently holds an open file descriptor inside dirPath.
func isStagingDirInUseByProc(dirPath string) bool {
	candidates := []string{filepath.Clean(dirPath)}
	if resolved, err := filepath.EvalSymlinks(dirPath); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != candidates[0] {
			candidates = append(candidates, resolved)
		}
	}

	procs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		return false
	}
	for _, proc := range procs {
		commBytes, err := os.ReadFile(filepath.Join(proc, "comm"))
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(commBytes))
		if !strings.HasPrefix(comm, "makemkvcon") && comm != "ffprobe" {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(proc, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(proc, "fd", fd.Name()))
			if err != nil {
				continue
			}
			// Linux appends " (deleted)" to readlink targets of unlinked open files.
			target = strings.TrimSuffix(target, " (deleted)")
			for _, dir := range candidates {
				if target == dir || strings.HasPrefix(target, dir+string(filepath.Separator)) {
					return true
				}
			}
		}
	}
	return false
}
