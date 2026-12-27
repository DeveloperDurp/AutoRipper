//go:build linux

package service

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	atRemoveDir       = 0x200 // AT_REMOVEDIR
	resolveNoXdev     = 0x01  // RESOLVE_NO_XDEV (blocks mount points and bind mounts)
	resolveNoSymlinks = 0x04  // RESOLVE_NO_SYMLINKS
)

type linuxOpenHow struct{ flags, mode, resolve uint64 }

func pathErr(op, path string, err error) error { return &os.PathError{Op: op, Path: path, Err: err} }

var (
	openDirNoXdevAtFn = openDirNoXdevAt
	flockDirFn        = syscall.Flock
	fstatLockDirFn    = syscall.Fstat
)

func openDirNoXdevAt(parentFD int, name string) (int, error) {
	ptr, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	sysno := uintptr(437)
	switch runtime.GOARCH {
	case "mips", "mipsle":
		sysno = 4437
	case "mips64", "mips64le":
		sysno = 5437
	}
	how := linuxOpenHow{
		flags:   uint64(syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC),
		resolve: resolveNoXdev | resolveNoSymlinks,
	}
	r1, _, errno := syscall.Syscall6(sysno, uintptr(parentFD), uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
	runtime.KeepAlive(ptr)
	runtime.KeepAlive(&how)
	if errno == 0 {
		return int(r1), nil
	}
	return -1, errno
}

func tryStagingLock(fd int) error {
	err := flockDirFn(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return errStagingBusy
	case errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENOSYS), errors.Is(err, syscall.EINVAL):
		return errStagingLockUnsupported
	}
	return err
}

func allowOwnedLockFallback(err error) bool {
	// ENOLCK can be transient. Preserve the owner fallback but retry it for orphans.
	return errors.Is(err, errStagingLockUnsupported) || errors.Is(err, syscall.ENOLCK)
}

func lockStagingDir(dirPath string, requireLock bool) (func(), stagingIdentity, bool, error) {
	fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, stagingIdentity{}, false, pathErr("open", dirPath, os.ErrNotExist)
		}
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return nil, stagingIdentity{}, true, pathErr("open", dirPath, err)
		}
		return nil, stagingIdentity{}, false, pathErr("open", dirPath, err)
	}
	var st syscall.Stat_t
	if err := fstatLockDirFn(fd, &st); err != nil {
		_ = syscall.Close(fd)
		return nil, stagingIdentity{}, true, pathErr("fstat", dirPath, err)
	}
	id := stagingIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), valid: true}
	if err := tryStagingLock(fd); err != nil {
		_ = syscall.Close(fd)
		if !requireLock && allowOwnedLockFallback(err) {
			return func() {}, id, false, nil
		}
		if errors.Is(err, errStagingBusy) {
			return nil, stagingIdentity{}, true, nil
		}
		return nil, stagingIdentity{}, false, pathErr("flock", dirPath, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() { _ = flockDirFn(fd, syscall.LOCK_UN); _ = syscall.Close(fd) })
	}, id, false, nil
}

func isOwnedByService(entryInfo, rootInfo os.FileInfo) bool {
	est, ok := entryInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	var rst *syscall.Stat_t
	if rootInfo != nil {
		rst, _ = rootInfo.Sys().(*syscall.Stat_t)
	}
	return isOwnedUIDFor(est.Uid, uint32(os.Geteuid()), rst)
}

func identityMatchesFileInfo(id stagingIdentity, info os.FileInfo) bool {
	if !id.valid || info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Dev) == id.dev && uint64(st.Ino) == id.ino
}

func isOwnedUIDFor(entryUID, euid uint32, parentSt *syscall.Stat_t) bool {
	return entryUID == euid || (parentSt != nil && parentSt.Mode&syscall.S_ISVTX == 0 && entryUID == parentSt.Uid)
}

func isPlatformNonTransientCleanupErr(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.ENOSYS)
}

func removeStagingDirOnce(path string, expectedID stagingIdentity) error {
	clean := filepath.Clean(path)
	base := filepath.Base(clean)
	if !stagingDirNameRe.MatchString(base) || strings.ContainsRune(base, filepath.Separator) {
		return pathErr("remove", path, errInvalidStagingDir)
	}
	parentFD, err := syscall.Open(filepath.Dir(clean), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return pathErr("open", filepath.Dir(clean), err)
	}
	defer syscall.Close(parentFD)
	var parentSt syscall.Stat_t
	if err := syscall.Fstat(parentFD, &parentSt); err != nil {
		return pathErr("fstat", filepath.Dir(clean), err)
	}
	return removeDirAt(parentFD, &parentSt, base, clean, true, expectedID)
}

func removeDirAt(parentFD int, parentSt *syscall.Stat_t, name, displayPath string, topLevel bool, expectedID stagingIdentity) error {
	dirFD, err := openDirNoXdevAtFn(parentFD, name)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return pathErr("openat2", displayPath, err)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(dirFD, &st); err != nil {
		_ = syscall.Close(dirFD)
		return pathErr("fstat", displayPath, err)
	}
	failClose := func(op string, e error) error { _ = syscall.Close(dirFD); return pathErr(op, displayPath, e) }
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return failClose("fstat", syscall.ENOTDIR)
	}
	if parentSt != nil && st.Dev != parentSt.Dev {
		return failClose("fstat", syscall.EXDEV)
	}
	if topLevel {
		if expectedID.valid && (uint64(st.Dev) != expectedID.dev || uint64(st.Ino) != expectedID.ino) {
			return failClose("fstat", errStagingIdentityMismatch)
		}
		if !(expectedID.valid && expectedID.createdByService) && !isOwnedUIDFor(st.Uid, uint32(os.Geteuid()), parentSt) {
			return failClose("fstat", syscall.EPERM)
		}
		if err := tryStagingLock(dirFD); err != nil && !(expectedID.valid && expectedID.createdByService && allowOwnedLockFallback(err)) {
			return failClose("flock", err)
		}
	}
	if st.Mode&0o700 != 0o700 {
		_ = syscall.Fchmod(dirFD, (st.Mode&0o777)|0o700)
	}
	dirFile := os.NewFile(uintptr(dirFD), displayPath)
	names, readErr := dirFile.Readdirnames(-1)
	if readErr != nil {
		_ = dirFile.Close()
		if errors.Is(readErr, syscall.ENOENT) {
			return nil
		}
		return pathErr("readdirnames", displayPath, readErr)
	}
	var firstErr error
	for _, child := range names {
		childPath := filepath.Join(displayPath, child)
		if err := unlinkAtFlags(int(dirFile.Fd()), child, 0); err != nil && !errors.Is(err, syscall.ENOENT) {
			if errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
				if subErr := removeDirAt(int(dirFile.Fd()), &st, child, childPath, false, stagingIdentity{}); subErr != nil && firstErr == nil {
					if errors.Is(subErr, syscall.ENOTDIR) || errors.Is(subErr, syscall.ELOOP) {
						firstErr = pathErr("unlinkat", childPath, err)
					} else {
						firstErr = subErr
					}
				}
			} else if firstErr == nil {
				firstErr = pathErr("unlinkat", childPath, err)
			}
		}
	}
	_ = dirFile.Close()
	if err := unlinkAtFlags(parentFD, name, atRemoveDir); err != nil && !errors.Is(err, syscall.ENOENT) {
		if firstErr != nil {
			return firstErr
		}
		return pathErr("unlinkat", displayPath, err)
	}
	return firstErr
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

func isStagingDirInUseByProc(dirPath string) bool {
	abs := absClean(dirPath)
	candidates := []string{abs}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil && filepath.Clean(resolved) != abs {
		candidates = append(candidates, filepath.Clean(resolved))
	}
	procs, _ := filepath.Glob("/proc/[0-9]*")
	for _, proc := range procs {
		if commBytes, err := os.ReadFile(filepath.Join(proc, "comm")); err == nil {
			if comm := strings.TrimSpace(string(commBytes)); strings.HasPrefix(comm, "makemkvcon") || comm == "ffprobe" {
				fds, _ := os.ReadDir(filepath.Join(proc, "fd"))
				for _, fd := range fds {
					if target, err := os.Readlink(filepath.Join(proc, "fd", fd.Name())); err == nil {
						target = strings.TrimSuffix(target, " (deleted)")
						for _, dir := range candidates {
							if target == dir || strings.HasPrefix(target, dir+string(filepath.Separator)) {
								return true
							}
						}
					}
				}
			}
		}
	}
	return false
}
