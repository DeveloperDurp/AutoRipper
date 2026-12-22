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

const (
	atRemoveDir       = 0x200 // Linux AT_REMOVEDIR
	atFDCWD           = -100  // Linux AT_FDCWD
	renameNoReplace   = 1     // Linux RENAME_NOREPLACE
	resolveNoXdev     = 0x01  // Linux RESOLVE_NO_XDEV (blocks mount points and bind mounts)
	resolveNoSymlinks = 0x04  // Linux RESOLVE_NO_SYMLINKS
)

type linuxOpenHow struct {
	flags   uint64
	mode    uint64
	resolve uint64
}

func openat2Sysno() uintptr {
	switch runtime.GOARCH {
	case "mips", "mipsle":
		return 4437
	case "mips64", "mips64le":
		return 5437
	default:
		return 437
	}
}

func openDirNoXdevAt(parentFD int, name string) (int, error) {
	ptr, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	how := linuxOpenHow{
		flags:   uint64(syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC),
		resolve: resolveNoXdev | resolveNoSymlinks,
	}
	r1, _, errno := syscall.Syscall6(
		openat2Sysno(),
		uintptr(parentFD),
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&how)),
		unsafe.Sizeof(how),
		0,
		0,
	)
	runtime.KeepAlive(ptr)
	runtime.KeepAlive(&how)
	if errno == 0 {
		return int(r1), nil
	}
	if errno == syscall.ENOSYS {
		// Pre-5.6 kernel fallback: O_DIRECTORY|O_NOFOLLOW plus st.Dev check in caller.
		return syscall.Openat(parentFD, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	}
	return -1, errno
}

func renameDirNoReplace(oldPath, newPath string) error {
	var sysno uintptr
	switch runtime.GOARCH {
	case "amd64":
		sysno = 316
	case "arm64":
		sysno = 276
	default:
		if _, err := os.Lstat(newPath); err == nil {
			return os.ErrExist
		}
		return os.Rename(oldPath, newPath)
	}
	oldPtr, err := syscall.BytePtrFromString(oldPath)
	if err != nil {
		return err
	}
	newPtr, err := syscall.BytePtrFromString(newPath)
	if err != nil {
		return err
	}
	cwdFD := atFDCWD
	_, _, errno := syscall.Syscall6(
		sysno,
		uintptr(cwdFD),
		uintptr(unsafe.Pointer(oldPtr)),
		uintptr(cwdFD),
		uintptr(unsafe.Pointer(newPtr)),
		uintptr(renameNoReplace),
		0,
	)
	runtime.KeepAlive(oldPtr)
	runtime.KeepAlive(newPtr)
	if errno == 0 {
		return nil
	}
	if errno == syscall.EEXIST {
		return &os.LinkError{Op: "renameat2", Old: oldPath, New: newPath, Err: os.ErrExist}
	}
	if errno == syscall.ENOSYS || errno == syscall.EINVAL || errno == syscall.EOPNOTSUPP || errno == syscall.ENOTSUP {
		if _, err := os.Lstat(newPath); err == nil {
			return os.ErrExist
		}
		return os.Rename(oldPath, newPath)
	}
	return &os.LinkError{Op: "renameat2", Old: oldPath, New: newPath, Err: errno}
}

func isFlockUnsupported(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOLCK) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EINVAL)
}

// lockStagingDir acquires a best-effort non-blocking exclusive flock on dirPath using
// O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC so symlinks and FIFOs are never followed or blocked on.
// Returns (unlock, identity, busy, permanentErr).
//   - If dirPath does not exist: (nil, zero, false, os.ErrNotExist)
//   - If dirPath is locked by another process: (nil, zero, true, nil)
//   - If dirPath is a symlink, non-directory, or unreadable (ELOOP/ENOTDIR/EACCES/EPERM):
//     fails closed with (nil, zero, true, err)
//   - If the filesystem does not support flock on directories (EOPNOTSUPP/ENOLCK/ENOSYS/EINVAL):
//     degrades gracefully with (noop, identity, false, nil)
func lockStagingDir(dirPath string) (func(), stagingIdentity, bool, error) {
	fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, stagingIdentity{}, false, &os.PathError{Op: "open", Path: dirPath, Err: os.ErrNotExist}
		}
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) ||
			errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return nil, stagingIdentity{}, true, &os.PathError{Op: "open", Path: dirPath, Err: err}
		}
		return nil, stagingIdentity{}, true, nil
	}
	var id stagingIdentity
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = syscall.Close(fd)
		return nil, stagingIdentity{}, true, &os.PathError{Op: "fstat", Path: dirPath, Err: err}
	}
	id = stagingIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), valid: true}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if isFlockUnsupported(err) {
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

func identityMatchesFileInfo(id stagingIdentity, info os.FileInfo) bool {
	if !id.valid || info == nil {
		return true
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	return uint64(st.Dev) == id.dev && uint64(st.Ino) == id.ino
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

// removeStagingDirOnce removes a staging directory using FD-anchored openat2/fstat/flock/fchmod/unlinkat
// syscalls. Top-level non-staging names, symlinks, non-directories, mount crossings (including
// same-filesystem bind mounts via RESOLVE_NO_XDEV), inode-mismatched replacements, busy locked
// directories, and foreign-owned directories are refused; child symlinks are unlinked without
// following; directory FDs (and the exclusive flock) are held during child deletion and closed
// before AT_REMOVEDIR.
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

func removeDirAt(parentFD int, parentSt *syscall.Stat_t, name, displayPath string, topLevel bool, expectedID stagingIdentity) error {
	dirFD, err := openDirNoXdevAt(parentFD, name)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "openat2", Path: displayPath, Err: err}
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
	if topLevel {
		if expectedID.valid {
			if uint64(st.Dev) != expectedID.dev || uint64(st.Ino) != expectedID.ino {
				_ = syscall.Close(dirFD)
				return &os.PathError{Op: "fstat", Path: displayPath, Err: errStagingIdentityMismatch}
			}
		}
		if !(expectedID.valid && expectedID.createdByService) && !isOwnedUIDFor(st.Uid, uint32(os.Geteuid()), parentSt) {
			_ = syscall.Close(dirFD)
			return &os.PathError{Op: "fstat", Path: displayPath, Err: syscall.EPERM}
		}
		// Hold an exclusive non-blocking flock across child deletion so an active rip
		// in another instance can never be recursively cleaned.
		if err := syscall.Flock(dirFD, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			if !isFlockUnsupported(err) {
				_ = syscall.Close(dirFD)
				return &os.PathError{Op: "flock", Path: displayPath, Err: errStagingBusy}
			}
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
	// Always close dirFD (releasing flock and FD) before calling unlinkat(AT_REMOVEDIR).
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
