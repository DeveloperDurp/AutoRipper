//go:build linux

package service

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLockStagingDirAndProcDetection(t *testing.T) {
	tmp := t.TempDir()
	sym, fifo := filepath.Join(tmp, ".disc-rip-50001"), filepath.Join(tmp, ".disc-rip-50002")
	requireNoError(t, os.Symlink(t.TempDir(), sym))
	requireNoError(t, syscall.Mkfifo(fifo, 0o600))
	probe := func(path string) error {
		u, _, err := lockStagingDir(path, true)
		if u != nil {
			u()
		}
		return err
	}
	if err := probe(sym); !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("symlink: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- probe(fifo) }()
	select {
	case err := <-done:
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("FIFO: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lockStagingDir blocked on FIFO")
	}
	if u, id, err := lockStagingDir(filepath.Join(tmp, ".disc-rip-50003"), true); !errors.Is(err, os.ErrNotExist) || id.valid {
		if u != nil {
			u()
		}
		t.Fatalf("missing: id=%+v err=%v", id, err)
	}

	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found")
	}
	data, err := os.ReadFile(sleepBin)
	requireNoError(t, err)
	fakeMKV := filepath.Join(t.TempDir(), "makemkvcon")
	requireNoError(t, os.WriteFile(fakeMKV, data, 0o755))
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
	t.Chdir(workDir)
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
	requireNoError(t, syscall.Lstat(orig, &origSt))
	origID := stagingIdentity{dev: uint64(origSt.Dev), ino: uint64(origSt.Ino), valid: true}

	requireNoError(t, os.Rename(orig, filepath.Join(outDir, "aside")))
	mustMkdir(t, orig)
	sentinel := filepath.Join(orig, "keep.mkv")
	requireNoError(t, os.WriteFile(sentinel, []byte("keep"), 0o644))
	if err := removeStagingDirOnce(orig, origID); !errors.Is(err, errStagingIdentityMismatch) {
		t.Fatalf("expected errStagingIdentityMismatch, got %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("replacement dir deleted: %v", err)
	}
	unlock, id, err := lockStagingDir(orig, true)
	if err != nil || !id.valid {
		t.Fatalf("lockStagingDir: id=%+v err=%v", id, err)
	}
	if _, _, err := lockStagingDir(orig, false); !errors.Is(err, errStagingBusy) {
		t.Fatalf("second lock: %v", err)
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

	// ENOSYS from openat2 must fail closed without touching children.
	enosysDir := filepath.Join(outDir, ".disc-rip-62002")
	mustMkdir(t, enosysDir)
	enoSentinel := filepath.Join(enosysDir, "keep.mkv")
	requireNoError(t, os.WriteFile(enoSentinel, []byte("keep"), 0o644))
	origOpen := openDirNoXdevAtFn
	openDirNoXdevAtFn = func(int, string) (int, error) { return -1, syscall.ENOSYS }
	err = removeStagingDirOnce(enosysDir, stagingIdentity{})
	openDirNoXdevAtFn = origOpen
	if !errors.Is(err, syscall.ENOSYS) {
		t.Fatalf("expected ENOSYS, got %v", err)
	}
	if _, err := os.Stat(enoSentinel); err != nil {
		t.Fatalf("ENOSYS sentinel deleted: %v", err)
	}

	// Unsupported flock (EOPNOTSUPP) with no visible /proc writer must skip orphan sweep
	// while still allowing the owning service to finish and clean up its own created rip.
	origFlock := flockDirFn
	flockDirFn = func(int, int) error { return syscall.EOPNOTSUPP }
	t.Cleanup(func() { flockDirFn = origFlock })

	checkSharedStaging(t, 0)
}

func TestStagingLockErrors(t *testing.T) {
	svc, dir := newCleanupService(t)
	long := filepath.Join(dir, strings.Repeat("x", 256))
	if _, _, err := lockStagingDir(long, true); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("unexpected open failure: err=%v", err)
	}

	origFlock := flockDirFn
	defer func() { flockDirFn = origFlock }()
	flockDirFn = func(int, int) error { return syscall.EIO }
	if n, errs := svc.CleanupStaleStaging(); n != 0 || len(errs) != 1 || !errors.Is(errs[0], syscall.EIO) {
		t.Errorf("flock sweep = %d, %v", n, errs)
	}
	if err := removeStagingDirOnce(dir, stagingIdentity{}); !errors.Is(err, syscall.EIO) {
		t.Errorf("flock during removal: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestSweepRefusesReplacedDirectory(t *testing.T) {
	svc, dir := newCleanupService(t)
	svc.isStagingInUseFn = func(path string) bool {
		requireNoError(t, os.Rename(path, path+"-aside"))
		mustMkdir(t, path)
		return false
	}
	n, errs := svc.CleanupStaleStaging()
	var pe *os.PathError
	if n != 0 || len(errs) != 1 || !errors.As(errs[0], &pe) || pe.Path != dir || pe.Op != "fstat" || !errors.Is(pe, errStagingIdentityMismatch) {
		t.Fatalf("replaced directory sweep = %d, %v", n, errs)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestStagingRetryDistinguishesUnsupportedLock(t *testing.T) {
	orig := flockDirFn
	defer func() { flockDirFn = orig }()
	for _, tc := range []struct {
		failure, want error
		retry         bool
	}{
		{syscall.EOPNOTSUPP, errStagingLockUnsupported, false},
		{syscall.EWOULDBLOCK, errStagingBusy, true},
		{syscall.ENOLCK, syscall.ENOLCK, true},
	} {
		svc, dir := newCleanupService(t)
		svc.retryStaleStaging.Store(true)
		locks := 0
		flockDirFn = func(_ int, op int) error {
			if op != syscall.LOCK_UN {
				locks++
				return tc.failure
			}
			return nil
		}
		err := svc.ShutdownContext(t.Context())
		if locks != 1 || !errors.Is(err, tc.want) || svc.retryStaleStaging.Load() != tc.retry {
			t.Errorf("lock with %v: locks=%d err=%v pending=%v", tc.failure, locks, err, svc.retryStaleStaging.Load())
		}
		if _, err := os.Stat(dir); err != nil {
			t.Fatal(err)
		}
	}
}
