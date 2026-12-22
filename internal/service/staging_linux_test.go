//go:build linux

package service

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLockStagingDirAndProcDetection(t *testing.T) {
	tmp := t.TempDir()
	sym, fifo := filepath.Join(tmp, ".disc-rip-50001"), filepath.Join(tmp, ".disc-rip-50002")
	_ = os.Symlink(t.TempDir(), sym)
	_ = syscall.Mkfifo(fifo, 0o600)
	if u, _, busy, err := lockStagingDir(sym); !busy || err == nil {
		if u != nil {
			u()
		}
		t.Fatalf("symlink: busy=%v err=%v", busy, err)
	}
	done := make(chan bool, 1)
	go func() {
		u, _, busy, err := lockStagingDir(fifo)
		if u != nil {
			u()
		}
		done <- busy && err != nil
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("expected FIFO rejected")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lockStagingDir blocked on FIFO")
	}
	if u, id, busy, err := lockStagingDir(filepath.Join(tmp, ".disc-rip-50003")); !errors.Is(err, os.ErrNotExist) || id.valid || busy {
		if u != nil {
			u()
		}
		t.Fatalf("missing: id=%+v busy=%v err=%v", id, busy, err)
	}

	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found")
	}
	data, _ := os.ReadFile(sleepBin)
	fakeMKV := filepath.Join(t.TempDir(), "makemkvcon")
	_ = os.WriteFile(fakeMKV, data, 0o755)
	workDir, name := t.TempDir(), ".disc-rip-60001"
	absDir := filepath.Join(workDir, name)
	mustMkdir(t, absDir)
	f, err := os.Create(filepath.Join(absDir, "title_t00.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(fakeMKV, "30")
	cmd.Stdout = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	origWD, _ := os.Getwd()
	_ = os.Chdir(workDir)
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	for _, p := range []string{absDir, name, "./" + name} {
		if !isStagingDirInUseByProc(p) {
			t.Fatalf("expected isStagingDirInUseByProc(%q) == true", p)
		}
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if isStagingDirInUseByProc(absDir) {
		t.Fatal("expected false after exit")
	}
}

func TestIsOwnedUIDAndIdentityAndLockRemoval(t *testing.T) {
	nonStickyNFS := &syscall.Stat_t{Uid: 65534, Mode: syscall.S_IFDIR | 0o755}
	nonStickySMB := &syscall.Stat_t{Uid: 0, Mode: syscall.S_IFDIR | 0o777}
	stickyTmp := &syscall.Stat_t{Uid: 0, Mode: syscall.S_IFDIR | syscall.S_ISVTX | 0o777}
	nonStickyNAS := &syscall.Stat_t{Uid: 1000, Mode: syscall.S_IFDIR | 0o755}
	for _, tc := range []struct {
		entry, euid uint32
		parent      *syscall.Stat_t
		want        bool
	}{
		{1000, 1000, stickyTmp, true}, {65534, 1000, nonStickyNFS, true}, {0, 1000, nonStickySMB, true},
		{0, 1000, stickyTmp, false}, {1001, 1000, stickyTmp, false}, {1001, 0, stickyTmp, false},
		{1001, 0, nonStickySMB, false}, {1000, 0, nonStickyNAS, true}, {2000, 0, nonStickyNAS, false},
	} {
		if got := isOwnedUIDFor(tc.entry, tc.euid, tc.parent); got != tc.want {
			t.Fatalf("isOwnedUIDFor(%d,%d) = %v, want %v", tc.entry, tc.euid, got, tc.want)
		}
	}

	outDir := t.TempDir()
	orig := filepath.Join(outDir, ".disc-rip-62001")
	mustMkdir(t, orig)
	var origSt syscall.Stat_t
	_ = syscall.Lstat(orig, &origSt)
	origID := stagingIdentity{dev: uint64(origSt.Dev), ino: uint64(origSt.Ino), valid: true}

	_ = os.Rename(orig, filepath.Join(outDir, "aside"))
	mustMkdir(t, orig)
	sentinel := filepath.Join(orig, "keep.mkv")
	_ = os.WriteFile(sentinel, []byte("keep"), 0o644)
	if err := removeStagingDirOnce(orig, origID); !errors.Is(err, errStagingIdentityMismatch) {
		t.Fatalf("expected errStagingIdentityMismatch, got %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("replacement dir deleted: %v", err)
	}
	unlock, id, busy, err := lockStagingDir(orig)
	if busy || err != nil || !id.valid {
		t.Fatalf("lockStagingDir: id=%+v busy=%v err=%v", id, busy, err)
	}
	if err := removeStagingDirOnce(orig, id); !errors.Is(err, errStagingBusy) {
		t.Fatalf("expected errStagingBusy, got %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("child deleted while locked: %v", err)
	}
	unlock()
	if err := removeStagingDirOnce(orig, id); err != nil {
		t.Fatalf("removal after unlock failed: %v", err)
	}
}
