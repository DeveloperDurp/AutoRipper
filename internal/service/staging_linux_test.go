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

func TestLockStagingDirRefusesSymlinkAndFIFOWithoutBlocking(t *testing.T) {
	tmp := t.TempDir()
	target := t.TempDir()

	// Symlink must fail closed with busy=true and non-nil permanent error.
	sym := filepath.Join(tmp, ".disc-rip-50001")
	if err := os.Symlink(target, sym); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	unlock, _, busy, permErr := lockStagingDir(sym)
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
		u, _, fifoBusy, fifoErr = lockStagingDir(fifo)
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

	// Non-existent path must return os.ErrNotExist (not a silent valid=false success).
	missing := filepath.Join(tmp, ".disc-rip-50003")
	uMiss, idMiss, busyMiss, errMiss := lockStagingDir(missing)
	if uMiss != nil {
		uMiss()
	}
	if !errors.Is(errMiss, os.ErrNotExist) || idMiss.valid || busyMiss {
		t.Fatalf("expected os.ErrNotExist on missing path, got id=%+v busy=%v err=%v", idMiss, busyMiss, errMiss)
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

func TestIsOwnedUIDForStickyAndMappedMounts(t *testing.T) {
	nonStickyNFS := &syscall.Stat_t{Uid: 65534, Mode: syscall.S_IFDIR | 0o755}
	nonStickySMB := &syscall.Stat_t{Uid: 0, Mode: syscall.S_IFDIR | 0o777}
	stickyTmp := &syscall.Stat_t{Uid: 0, Mode: syscall.S_IFDIR | syscall.S_ISVTX | 0o777}
	nonStickyNAS := &syscall.Stat_t{Uid: 1000, Mode: syscall.S_IFDIR | 0o755}

	cases := []struct {
		name     string
		entryUID uint32
		euid     uint32
		parent   *syscall.Stat_t
		want     bool
	}{
		{"same uid always allowed", 1000, 1000, stickyTmp, true},
		{"non-root on non-sticky NFS all_squash allowed", 65534, 1000, nonStickyNFS, true},
		{"non-root on non-sticky SMB/exFAT uid=0 allowed", 0, 1000, nonStickySMB, true},
		{"non-root on sticky /tmp rejects root entry", 0, 1000, stickyTmp, false},
		{"non-root on sticky /tmp rejects other user entry", 1001, 1000, stickyTmp, false},
		{"root on sticky /tmp rejects other user entry", 1001, 0, stickyTmp, false},
		{"root on non-sticky root-owned shared dir rejects third-party user", 1001, 0, nonStickySMB, false},
		{"root on non-sticky NAS mount allows parent uid", 1000, 0, nonStickyNAS, true},
		{"root on non-sticky NAS mount rejects unrelated third-party uid", 2000, 0, nonStickyNAS, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isOwnedUIDFor(tc.entryUID, tc.euid, tc.parent); got != tc.want {
				t.Fatalf("isOwnedUIDFor(entry=%d, euid=%d, parent={uid:%d,mode:%o}) = %v, want %v",
					tc.entryUID, tc.euid, tc.parent.Uid, tc.parent.Mode, got, tc.want)
			}
		})
	}
}

func TestLockStagingDirCapturesIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".disc-rip-61001")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	unlock, id, busy, permErr := lockStagingDir(dir)
	if busy || permErr != nil {
		t.Fatalf("expected lockStagingDir to succeed, busy=%v err=%v", busy, permErr)
	}
	defer unlock()
	if !id.valid || id.ino == 0 {
		t.Fatalf("expected valid stagingIdentity with non-zero inode, got %+v", id)
	}
}

func TestPendingRetryRefusesSameOwnerReplacementInode(t *testing.T) {
	outDir := t.TempDir()
	origDir := filepath.Join(outDir, ".disc-rip-62001")
	if err := os.MkdirAll(origDir, 0o700); err != nil {
		t.Fatalf("mkdir origDir: %v", err)
	}

	svc := New(Config{OutputDir: outDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	// Simulate startup sweep failing transiently so origDir (with its captured inode identity) is queued.
	failOnce := true
	svc.removeStagingFn = func(p string) error {
		if failOnce {
			failOnce = false
			return errors.New("simulated EBUSY")
		}
		return removeStagingDirOnce(p, stagingIdentity{})
	}
	if removed, _ := svc.CleanupStaleStaging(); removed != 0 {
		t.Fatalf("expected 0 removed on simulated failure, got %d", removed)
	}
	svc.removeStagingFn = nil

	// Rename the original aside and create a brand-new same-owner directory at the same path.
	aside := filepath.Join(outDir, "renamed-aside")
	if err := os.Rename(origDir, aside); err != nil {
		t.Fatalf("rename origDir aside: %v", err)
	}
	if err := os.MkdirAll(origDir, 0o700); err != nil {
		t.Fatalf("mkdir replacement origDir: %v", err)
	}
	replacementSentinel := filepath.Join(origDir, "keep.mkv")
	if err := os.WriteFile(replacementSentinel, []byte("new-owner-data"), 0o644); err != nil {
		t.Fatalf("write replacement sentinel: %v", err)
	}

	// RetryPendingCleanups must refuse the different-inode replacement and evict the stale pending entry.
	if got := svc.RetryPendingCleanups(); got != 0 {
		t.Fatalf("expected 0 removed for replaced inode, got %d", got)
	}
	if _, err := os.Stat(replacementSentinel); err != nil {
		t.Fatalf("expected same-owner replacement directory untouched, err=%v", err)
	}
	svc.mu.RLock()
	pendingRemaining := len(svc.pendingCleanups)
	svc.mu.RUnlock()
	if pendingRemaining != 0 {
		t.Fatalf("expected replaced entry evicted from pendingCleanups, got %d remaining", pendingRemaining)
	}

	// Also verify direct removeStagingDirOnce refuses a mismatched expectedID even for same owner.
	var asideSt syscall.Stat_t
	if err := syscall.Lstat(aside, &asideSt); err != nil {
		t.Fatalf("lstat aside: %v", err)
	}
	asideID := stagingIdentity{dev: uint64(asideSt.Dev), ino: uint64(asideSt.Ino), valid: true}
	err := removeStagingDirOnce(origDir, asideID)
	if !errors.Is(err, errStagingIdentityMismatch) {
		t.Fatalf("expected errStagingIdentityMismatch, got %v", err)
	}
	if _, err := os.Stat(replacementSentinel); err != nil {
		t.Fatalf("expected replacement sentinel untouched after direct mismatch check, err=%v", err)
	}
}

func TestRemoveStagingDirOnceRefusesFlockLockedDirWithoutDeletingChildren(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".disc-rip-63001")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	child := filepath.Join(dir, "active.mkv")
	if err := os.WriteFile(child, []byte("in-progress"), 0o644); err != nil {
		t.Fatalf("write child: %v", err)
	}

	unlock, id, busy, permErr := lockStagingDir(dir)
	if busy || permErr != nil {
		t.Fatalf("lockStagingDir failed: busy=%v err=%v", busy, permErr)
	}
	defer unlock()

	err := removeStagingDirOnce(dir, id)
	if !errors.Is(err, errStagingBusy) {
		t.Fatalf("expected errStagingBusy on locked dir, got %v", err)
	}
	if _, err := os.Stat(child); err != nil {
		t.Fatalf("expected child file untouched when dir is locked, err=%v", err)
	}

	// Once unlocked, removal succeeds cleanly.
	unlock()
	if err := removeStagingDirOnce(dir, id); err != nil {
		t.Fatalf("expected removal to succeed after unlock, got %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected dir removed after unlock, err=%v", err)
	}
}
