//go:build linux

package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLockStagingDirRefusesSymlinkAndFIFOWithoutBlocking(t *testing.T) {
	tmp := t.TempDir()
	target := t.TempDir()

	// Symlink must fail closed with busy=true and non-nil permanent error.
	sym := filepath.Join(tmp, ".disc-rip-50001")
	if err := os.Symlink(target, sym); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	unlock, busy, permErr := lockStagingDir(sym)
	if unlock != nil {
		unlock()
	}
	if !busy || permErr == nil {
		t.Fatalf("expected symlink lockStagingDir to fail closed, got busy=%v permErr=%v", busy, permErr)
	}

	// FIFO must fail closed immediately without blocking for a writer.
	fifo := filepath.Join(tmp, ".disc-rip-50002")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	var fifoBusy bool
	var fifoErr error
	go func() {
		defer close(done)
		var u func()
		u, fifoBusy, fifoErr = lockStagingDir(fifo)
		if u != nil {
			u()
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("lockStagingDir blocked on FIFO instead of failing immediately with O_DIRECTORY")
	}
	if !fifoBusy || fifoErr == nil {
		t.Fatalf("expected FIFO lockStagingDir to fail closed, got busy=%v permErr=%v", fifoBusy, fifoErr)
	}
}

func TestIsStagingDirInUseByProcRelativeAndAbsolutePaths(t *testing.T) {
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep binary not found")
	}
	sleepBytes, err := os.ReadFile(sleepBin)
	if err != nil {
		t.Fatalf("read sleep binary: %v", err)
	}

	binDir := t.TempDir()
	fakeMKVBin := filepath.Join(binDir, "makemkvcon")
	if err := os.WriteFile(fakeMKVBin, sleepBytes, 0o755); err != nil {
		t.Fatalf("write fake makemkvcon binary: %v", err)
	}

	workDir := t.TempDir()
	stagingName := ".disc-rip-60001"
	absStaging := filepath.Join(workDir, stagingName)
	if err := os.MkdirAll(absStaging, 0o700); err != nil {
		t.Fatalf("mkdir absStaging: %v", err)
	}
	mkvFile, err := os.Create(filepath.Join(absStaging, "title_t00.mkv"))
	if err != nil {
		t.Fatalf("create mkv file: %v", err)
	}
	defer mkvFile.Close()

	cmd := exec.Command(fakeMKVBin, "30")
	cmd.Stdout = mkvFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake makemkvcon: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// Verify both absolute and relative paths detect the live makemkvcon process.
	if !isStagingDirInUseByProc(absStaging) {
		t.Fatalf("expected isStagingDirInUseByProc(%q) to return true while fake makemkvcon holds open FD", absStaging)
	}
	if !isStagingDirInUseByProc(stagingName) {
		t.Fatalf("expected isStagingDirInUseByProc(%q) to return true for relative path", stagingName)
	}
	if !isStagingDirInUseByProc("./" + stagingName) {
		t.Fatalf("expected isStagingDirInUseByProc(%q) to return true for ./relative path", "./"+stagingName)
	}

	// After terminating the process, it must no longer report in-use.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if isStagingDirInUseByProc(absStaging) {
		t.Fatalf("expected isStagingDirInUseByProc(%q) to return false after process exit", absStaging)
	}
}
