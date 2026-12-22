//go:build linux

package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestLockStagingDirAndProcDetection(t *testing.T) {
	tmp := t.TempDir()
	sym, fifo := filepath.Join(tmp, ".disc-rip-50001"), filepath.Join(tmp, ".disc-rip-50002")
	_ = os.Symlink(t.TempDir(), sym)
	_ = syscall.Mkfifo(fifo, 0o600)
	if u, _, busy, err := lockStagingDir(sym, true); !busy || err == nil {
		if u != nil {
			u()
		}
		t.Fatalf("symlink: busy=%v err=%v", busy, err)
	}
	done := make(chan bool, 1)
	go func() {
		u, _, busy, err := lockStagingDir(fifo, true)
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
	if u, id, busy, err := lockStagingDir(filepath.Join(tmp, ".disc-rip-50003"), true); !errors.Is(err, os.ErrNotExist) || id.valid || busy {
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
	unlock, id, busy, err := lockStagingDir(orig, true)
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

	// ENOSYS from openat2 must fail closed without touching children.
	enosysDir := filepath.Join(outDir, ".disc-rip-62002")
	mustMkdir(t, enosysDir)
	enoSentinel := filepath.Join(enosysDir, "keep.mkv")
	_ = os.WriteFile(enoSentinel, []byte("keep"), 0o644)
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
	shared := t.TempDir()
	origFlock := flockDirFn
	flockDirFn = func(int, int) error { return syscall.EOPNOTSUPP }
	t.Cleanup(func() { flockDirFn = origFlock })

	started, release := make(chan string, 1), make(chan struct{})
	mk := scriptedStagingMKV{fn: func(ctx context.Context, staging string) (string, error) {
		_ = os.WriteFile(filepath.Join(staging, "title_t00.mkv"), []byte("active"), 0o644)
		started <- staging
		<-release
		return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
	}}
	dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-nolock", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true}}
	svcA := New(Config{OutputDir: shared, StagingDir: shared}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	svcB := New(Config{OutputDir: shared, StagingDir: shared}, dm, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svcA.Shutdown()
	defer svcB.Shutdown()
	svcB.isStagingInUseFn = func(string) bool { return false }
	_ = svcA.Scan(context.Background(), "")
	_ = svcA.Extract(context.Background(), model.ExtractRequest{ScanID: svcA.State().Scan.ScanID, Items: []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "NoLock"}}})
	activeDir := <-started
	if n, errs := svcB.CleanupStaleStaging(); len(errs) != 0 || n != 0 {
		t.Fatalf("expected EOPNOTSUPP sweep to skip active dir (0 removed), got (%d, %v)", n, errs)
	}
	if _, err := os.Stat(filepath.Join(activeDir, "title_t00.mkv")); err != nil {
		t.Fatalf("active dir deleted on EOPNOTSUPP FS: %v", err)
	}
	close(release)
	if err := svcA.WaitWorkers(context.Background()); err != nil || svcA.State().Phase != "done" {
		t.Fatalf("svcA failed: err=%v phase=%q", err, svcA.State().Phase)
	}
	assertNoStagingDirs(t, shared)
}
