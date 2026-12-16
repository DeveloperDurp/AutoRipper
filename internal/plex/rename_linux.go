//go:build linux

package plex

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	atFDCWD         = -100
	renameNoReplace = 1
)

func linkAt(oldDirFD int, oldPath string, newDirFD int, newName string) error {
	oldPtr, err := syscall.BytePtrFromString(oldPath)
	if err != nil {
		return err
	}
	newPtr, err := syscall.BytePtrFromString(newName)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall6(
		syscall.SYS_LINKAT,
		uintptr(oldDirFD),
		uintptr(unsafe.Pointer(oldPtr)),
		uintptr(newDirFD),
		uintptr(unsafe.Pointer(newPtr)),
		0,
		0,
	)
	runtime.KeepAlive(oldPtr)
	runtime.KeepAlive(newPtr)
	if errno != 0 {
		return &os.LinkError{Op: "linkat", Old: oldPath, New: newName, Err: errno}
	}
	return nil
}

func renameAtNoReplace(oldDirFD int, oldPath string, newDirFD int, newName string) error {
	var sysno uintptr
	switch runtime.GOARCH {
	case "amd64":
		sysno = 316
	case "arm64":
		sysno = 276
	default:
		return syscall.ENOSYS
	}
	oldPtr, err := syscall.BytePtrFromString(oldPath)
	if err != nil {
		return err
	}
	newPtr, err := syscall.BytePtrFromString(newName)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall6(
		sysno,
		uintptr(oldDirFD),
		uintptr(unsafe.Pointer(oldPtr)),
		uintptr(newDirFD),
		uintptr(unsafe.Pointer(newPtr)),
		uintptr(renameNoReplace),
		0,
	)
	runtime.KeepAlive(oldPtr)
	runtime.KeepAlive(newPtr)
	if errno != 0 {
		return &os.LinkError{Op: "renameat2", Old: oldPath, New: newName, Err: errno}
	}
	return nil
}

func openAtExclusive(dirFD int, name string) (*os.File, error) {
	fd, err := syscall.Openat(
		dirFD,
		name,
		syscall.O_CREAT|syscall.O_EXCL|syscall.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC,
		0o644,
	)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

func unlinkAt(dirFD int, name string) error {
	return syscall.Unlinkat(dirFD, name)
}
