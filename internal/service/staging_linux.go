//go:build linux

package service

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const atRemoveDir = 0x200 // Linux AT_REMOVEDIR

// lockStagingDir acquires a best-effort non-blocking exclusive flock on dirPath using
// O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC so symlinks and FIFOs are never followed or blocked on.
// Returns (unlock, identity, busy, permanentErr).
//   - If dirPath does not exist: (noop, zero, false, nil)
//   - If dirPath is locked by another process: (nil, zero, true, nil)
//   - If dirPath is a symlink, non-directory, or unreadable (ELOOP/ENOTDIR/EACCES/EPERM):
//     fails closed with (nil, zero, true, err)
//   - If the filesystem does not support flock on directories (EOPNOTSUPP/ENOLCK/ENOSYS/EINVAL):
//     degrades gracefully with (noop, identity, false, nil)
func lockStagingDir(dirPath string) (func(), stagingIdentity, bool, error) {
	fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return func() {}, stagingIdentity{}, false, nil
		}
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) ||
			errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return nil, stagingIdentity{}, true, &os.PathError{Op: "open", Path: dirPath, Err: err}
		}
		return nil, stagingIdentity{}, true, nil
	}
	var id stagingIdentity
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err == nil {
		id = stagingIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), valid: true}
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOLCK) ||
			errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) {
			return func() {}, id, false, nil
		}
		return nil, stagingIdentity{}, true, nil
	}
	var once sync.Once
	unlock := func() {
		once.Do(func() {
			_ = syscall.Flock(fd, syscall.LOCK_UN)
			_ = syscall.Close(fd)
		})
	}
	return unlock, id, false, nil
}

// isOwnedByService reports whether entryInfo is permitted to be cleaned up by this service.
// It allows entries owned by the current effective UID, and on non-sticky parent directories
// (such as NFS all_squash, SMB uid=N, exFAT/NTFS, or container bind mounts) also allows entries
// matching the parent directory's UID, while protecting sticky shared roots (e.g. /tmp) and
// third-party user directories.
func isOwnedByService(entryInfo, rootInfo os.FileInfo) bool {
	est, ok := entryInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	var rst *syscall.Stat_t
	if rootInfo != nil {
		if st, ok := rootInfo.Sys().(*syscall.Stat_t); ok {
			rst = st
		}
	}
	return isOwnedUIDFor(est.Uid, uint32(os.Geteuid()), rst)
}

func isOwnedUIDFor(entryUID, euid uint32, parentSt *syscall.Stat_t) bool {
	if entryUID == euid {
		return true
	}
	if parentSt != nil && parentSt.Mode&syscall.S_ISVTX == 0 && entryUID == parentSt.Uid {
		return true
	}
	return false
}

func isPlatformNonTransientCleanupErr(err error) bool {
	return errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EROFS) ||
		errors.Is(err, syscall.EXDEV)
}

// removeStagingDirOnce removes a staging directory using FD-anchored openat/fstat/fchmod/unlinkat
// syscalls. Top-level non-staging names, symlinks, non-directories, cross-mount entries, and
// foreign-owned directories (unless matching expectedID created by this service) are refused;
// child symlinks are unlinked without following; directory FDs are closed before AT_REMOVEDIR.
func removeStagingDirOnce(path string, expectedID stagingIdentity) error {
	clean := filepath.Clean(path)
	parentDir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if !stagingDirNameRe.MatchString(base) || strings.ContainsRune(base, filepath.Separator) {
		return &os.PathError{Op: "remove", Path: path, Err: errInvalidStagingDir}
	}

	parentFD, err := syscall.Open(parentDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "open", Path: parentDir, Err: err}
	}
	defer syscall.Close(parentFD)

	var parentSt syscall.Stat_t
	if err := syscall.Fstat(parentFD, &parentSt); err != nil {
		return &os.PathError{Op: "fstat", Path: parentDir, Err: err}
	}

	return removeDirAt(parentFD, &parentSt, base, clean, true, expectedID)
}

func removeDirAt(parentFD int, parentSt *syscall.Stat_t, name, displayPath string, checkOwner bool, expectedID stagingIdentity) error {
	dirFD, err := syscall.Openat(parentFD, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "openat", Path: displayPath, Err: err}
	}

	var st syscall.Stat_t
	if err := syscall.Fstat(dirFD, &st); err != nil {
		_ = syscall.Close(dirFD)
		return &os.PathError{Op: "fstat", Path: displayPath, Err: err}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		_ = syscall.Close(dirFD)
		return &os.PathError{Op: "fstat", Path: displayPath, Err: syscall.ENOTDIR}
	}
	if parentSt != nil && st.Dev != parentSt.Dev {
		_ = syscall.Close(dirFD)
		return &os.PathError{Op: "fstat", Path: displayPath, Err: syscall.EXDEV}
	}
	if checkOwner {
		matchesCreated := expectedID.valid && uint64(st.Dev) == expectedID.dev && uint64(st.Ino) == expectedID.ino
		if !matchesCreated && !isOwnedUIDFor(st.Uid, uint32(os.Geteuid()), parentSt) {
			_ = syscall.Close(dirFD)
			return &os.PathError{Op: "fstat", Path: displayPath, Err: syscall.EPERM}
		}
	}
	if st.Mode&0o700 != 0o700 {
		_ = syscall.Fchmod(dirFD, (st.Mode&0o777)|0o700)
	}

	dirFile := os.NewFile(uintptr(dirFD), displayPath)
	names, readErr := dirFile.Readdirnames(-1)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		_ = dirFile.Close()
		if errors.Is(readErr, syscall.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "readdirnames", Path: displayPath, Err: readErr}
	}

	var firstErr error
	for _, child := range names {
		if child == "." || child == ".." {
			continue
		}
		if err := removeChildAt(int(dirFile.Fd()), &st, child, filepath.Join(displayPath, child)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	runtime.KeepAlive(dirFile)
	// Always close dirFD before calling unlinkat(AT_REMOVEDIR) on this directory.
	_ = dirFile.Close()

	if err := unlinkAtFlags(parentFD, name, atRemoveDir); err != nil && !errors.Is(err, syscall.ENOENT) {
		if firstErr != nil {
			return firstErr
		}
		return &os.PathError{Op: "unlinkat", Path: displayPath, Err: err}
	}
	return firstErr
}

func removeChildAt(dirFD int, dirSt *syscall.Stat_t, name, displayPath string) error {
	err := unlinkAtFlags(dirFD, name, 0)
	if err == nil || errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if !errors.Is(err, syscall.EISDIR) && !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
		return &os.PathError{Op: "unlinkat", Path: displayPath, Err: err}
	}
	subErr := removeDirAt(dirFD, dirSt, name, displayPath, false, stagingIdentity{})
	if subErr == nil {
		return nil
	}
	if errors.Is(subErr, syscall.ENOTDIR) || errors.Is(subErr, syscall.ELOOP) {
		return &os.PathError{Op: "unlinkat", Path: displayPath, Err: err}
	}
	return subErr
}

func unlinkAtFlags(dirFD int, name string, flags int) error {
	ptr, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall(syscall.SYS_UNLINKAT, uintptr(dirFD), uintptr(unsafe.Pointer(ptr)), uintptr(flags))
	runtime.KeepAlive(ptr)
	if errno != 0 {
		return errno
	}
	return nil
}

// isStagingDirInUseByProc reports whether any live makemkvcon or ffprobe process
// currently holds an open file descriptor inside dirPath.
func isStagingDirInUseByProc(dirPath string) bool {
	abs, err := filepath.Abs(dirPath)
	if err != nil {
		abs = filepath.Clean(dirPath)
	}
	candidates := []string{filepath.Clean(abs)}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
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
