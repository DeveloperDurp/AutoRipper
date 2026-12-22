package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestCleanupStaleStagingRemovesOrphansAndPreservesSafety(t *testing.T) {
	outDir := t.TempDir()
	stagingDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideSentinel := filepath.Join(outsideDir, "keep.mkv")
	if err := os.WriteFile(outsideSentinel, []byte("precious"), 0o644); err != nil {
		t.Fatalf("write outside sentinel: %v", err)
	}

	// Leftover orphan dirs in stagingDir and outDir (including empty, non-empty, and read-only 0500).
	orphanEmpty := filepath.Join(stagingDir, ".disc-rip-10001")
	orphanWithMKV := filepath.Join(stagingDir, ".disc-rip-10002")
	orphanInOut := filepath.Join(outDir, ".disc-rip-10003")
	orphanReadOnly := filepath.Join(stagingDir, ".disc-rip-10004")
	for _, d := range []string{orphanEmpty, orphanWithMKV, orphanInOut, orphanReadOnly} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(orphanWithMKV, "title_t00.mkv"), []byte("partial"), 0o644); err != nil {
		t.Fatalf("write partial mkv: %v", err)
	}
	roSub := filepath.Join(orphanReadOnly, "sub")
	if err := os.MkdirAll(roSub, 0o700); err != nil {
		t.Fatalf("mkdir roSub: %v", err)
	}
	roFile := filepath.Join(roSub, "locked.mkv")
	if err := os.WriteFile(roFile, []byte("partial"), 0o400); err != nil {
		t.Fatalf("write roFile: %v", err)
	}
	if runtime.GOOS == "linux" {
		if err := os.Chmod(roSub, 0o500); err != nil {
			t.Fatalf("chmod roSub: %v", err)
		}
		if err := os.Chmod(orphanReadOnly, 0o500); err != nil {
			t.Fatalf("chmod orphanReadOnly: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(orphanReadOnly, 0o700)
			_ = os.Chmod(roSub, 0o700)
		})
	}

	// Entries that MUST NOT be deleted.
	unrelatedMovie := filepath.Join(outDir, "The Matrix")
	unrelatedHidden := filepath.Join(outDir, ".plex")
	nonNumericDir := filepath.Join(stagingDir, ".disc-rip-abc")
	regularFile := filepath.Join(stagingDir, ".disc-rip-20001")
	symlinkDir := filepath.Join(stagingDir, ".disc-rip-20002")
	activeDir := filepath.Join(stagingDir, ".disc-rip-20003")
	procBusyDir := filepath.Join(stagingDir, ".disc-rip-20004")
	lockedDir := filepath.Join(stagingDir, ".disc-rip-20005")
	for _, d := range []string{unrelatedMovie, unrelatedHidden, nonNumericDir, activeDir, procBusyDir, lockedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(regularFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if err := os.Symlink(outsideDir, symlinkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	unlockLocked, _, busy, permErr := lockStagingDir(lockedDir)
	if busy || permErr != nil {
		t.Fatalf("expected initial flock on lockedDir to succeed, busy=%v err=%v", busy, permErr)
	}
	defer unlockLocked()

	svc := New(Config{OutputDir: outDir, StagingDir: stagingDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	svc.cleanupSleep = func(time.Duration) {}
	svc.markActiveStaging(activeDir)
	svc.isStagingInUseFn = func(p string) bool {
		return canonicalStagingPath(p) == canonicalStagingPath(procBusyDir)
	}

	removed, errs := svc.CleanupStaleStaging()
	if len(errs) != 0 {
		t.Fatalf("unexpected cleanup errors: %v", errs)
	}
	wantRemoved := 4
	if runtime.GOOS != "linux" {
		// On non-Linux, lockStagingDir is a no-op so lockedDir is also eligible.
		wantRemoved = 5
	}
	if removed != wantRemoved {
		t.Fatalf("CleanupStaleStaging removed %d, want %d", removed, wantRemoved)
	}

	for _, gone := range []string{orphanEmpty, orphanWithMKV, orphanInOut, orphanReadOnly} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected orphan %s to be removed, stat err=%v", gone, err)
		}
	}
	for _, keep := range []string{unrelatedMovie, unrelatedHidden, nonNumericDir, regularFile, symlinkDir, outsideSentinel, activeDir, procBusyDir} {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("expected %s to remain untouched, stat err=%v", keep, err)
		}
	}
	if runtime.GOOS == "linux" {
		if _, err := os.Lstat(lockedDir); err != nil {
			t.Fatalf("expected flock-locked %s to be skipped, stat err=%v", lockedDir, err)
		}
		// Once unlocked, a subsequent cleanup removes it.
		unlockLocked()
		removed2, errs2 := svc.CleanupStaleStaging()
		if len(errs2) != 0 || removed2 != 1 {
			t.Fatalf("expected 1 removal after unlock, got removed=%d errs=%v", removed2, errs2)
		}
		if _, err := os.Lstat(lockedDir); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed after unlock, err=%v", lockedDir, err)
		}
	}
}

func TestRemoveStagingDirRefusesTopLevelSymlinkAndDoesNotFollowChildSymlinks(t *testing.T) {
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "do-not-delete.txt")
	if err := os.WriteFile(sentinel, []byte("safe"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	// Child symlink inside a real staging dir: symlink is unlinked, target untouched.
	staging := filepath.Join(t.TempDir(), ".disc-rip-99999")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(staging, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := removeStagingDir(staging, func(time.Duration) {}); err != nil {
		t.Fatalf("removeStagingDir failed: %v", err)
	}
	if _, err := os.Lstat(staging); !os.IsNotExist(err) {
		t.Fatalf("expected staging dir removed, err=%v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("expected child symlink target sentinel untouched, err=%v", err)
	}

	// Top-level symlink swapped in place of staging dir: MUST be refused without unlinking.
	topLink := filepath.Join(t.TempDir(), ".disc-rip-88888")
	if err := os.Symlink(outside, topLink); err != nil {
		t.Fatalf("top symlink: %v", err)
	}
	if err := removeStagingDir(topLink, func(time.Duration) {}); err == nil {
		t.Fatal("expected removeStagingDir to refuse top-level symlink")
	}
	if _, err := os.Lstat(topLink); err != nil {
		t.Fatalf("expected top-level symlink not to be unlinked, err=%v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("expected top-level symlink target sentinel untouched, err=%v", err)
	}

	// Non-staging directory name must be refused by removeStagingDir as defense-in-depth.
	nonStaging := filepath.Join(t.TempDir(), "not-a-staging-dir")
	if err := os.MkdirAll(nonStaging, 0o700); err != nil {
		t.Fatalf("mkdir nonStaging: %v", err)
	}
	if err := removeStagingDir(nonStaging, func(time.Duration) {}); err == nil {
		t.Fatal("expected removeStagingDir to refuse non-staging directory name")
	}
	if _, err := os.Stat(nonStaging); err != nil {
		t.Fatalf("expected non-staging dir untouched, err=%v", err)
	}
}

func TestCleanupStagingAndPendingRetryRefuseSwappedLeafSymlinkWithoutLeakingMaps(t *testing.T) {
	outDir := t.TempDir()
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "precious-movie.mkv")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	svc := New(Config{OutputDir: outDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	svc.cleanupSleep = func(time.Duration) {}

	// 1. Active staging dir swapped to symlink before cleanupStaging runs.
	activePath := filepath.Join(outDir, ".disc-rip-54001")
	if err := os.MkdirAll(activePath, 0o700); err != nil {
		t.Fatalf("mkdir activePath: %v", err)
	}
	key := svc.markActiveStaging(activePath)
	if err := os.Remove(activePath); err != nil {
		t.Fatalf("remove activePath: %v", err)
	}
	if err := os.Symlink(outside, activePath); err != nil {
		t.Fatalf("symlink activePath: %v", err)
	}

	svc.cleanupStaging(key, nil, stagingIdentity{})

	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("cleanupStaging followed swapped leaf symlink and deleted target: %v", err)
	}
	if _, err := os.Lstat(activePath); err != nil {
		t.Fatalf("expected swapped leaf symlink not to be unlinked: %v", err)
	}
	svc.mu.RLock()
	activeCount := len(svc.activeStaging)
	pendingCount := len(svc.pendingCleanups)
	svc.mu.RUnlock()
	if activeCount != 0 {
		t.Fatalf("expected activeStaging cleaned up, got %d remaining", activeCount)
	}
	if pendingCount != 0 {
		t.Fatalf("expected refused symlink not enqueued in pendingCleanups, got %d", pendingCount)
	}

	// 2. Pending staging dir swapped to symlink before RetryPendingCleanups runs.
	pendingPath := filepath.Join(outDir, ".disc-rip-54002")
	if err := os.MkdirAll(pendingPath, 0o700); err != nil {
		t.Fatalf("mkdir pendingPath: %v", err)
	}
	svc.enqueuePendingCleanup(pendingPath, stagingIdentity{})
	if err := os.Remove(pendingPath); err != nil {
		t.Fatalf("remove pendingPath: %v", err)
	}
	if err := os.Symlink(outside, pendingPath); err != nil {
		t.Fatalf("symlink pendingPath: %v", err)
	}

	if got := svc.RetryPendingCleanups(); got != 0 {
		t.Fatalf("expected 0 removed on swapped pending symlink, got %d", got)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("RetryPendingCleanups followed swapped leaf symlink and deleted target: %v", err)
	}
	if _, err := os.Lstat(pendingPath); err != nil {
		t.Fatalf("expected swapped pending symlink not to be unlinked: %v", err)
	}
	svc.mu.RLock()
	pendingAfter := len(svc.pendingCleanups)
	svc.mu.RUnlock()
	if pendingAfter != 0 {
		t.Fatalf("expected swapped pending symlink evicted from pendingCleanups, got %d remaining", pendingAfter)
	}
}

func TestActiveStagingCanonicalizesRelativeAndSymlinkAliases(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("mkdir real: %v", err)
	}
	aliasDir := filepath.Join(base, "alias")
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(realDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	svc := New(Config{OutputDir: aliasDir, StagingDir: "."}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if roots := svc.stagingSearchRoots(); len(roots) != 1 {
		t.Fatalf("expected symlinked/relative StagingDir and OutputDir to deduplicate to 1 root, got %v", roots)
	}

	relStaging := ".disc-rip-90001"
	if err := os.MkdirAll(relStaging, 0o700); err != nil {
		t.Fatalf("mkdir relStaging: %v", err)
	}
	svc.markActiveStaging(relStaging)

	if !svc.isActiveStaging(filepath.Join(realDir, relStaging)) {
		t.Fatal("expected absolute path to match active staging marked via relative path")
	}
	if !svc.isActiveStaging(filepath.Join(aliasDir, relStaging)) {
		t.Fatal("expected symlinked alias path to match active staging marked via relative path")
	}
}

func TestCleanupStaleStagingSkipsConfiguredLibraryOverlap(t *testing.T) {
	base := t.TempDir()
	ripsDir := filepath.Join(base, "rips")
	libDir := filepath.Join(ripsDir, ".disc-rip-123", "library")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatalf("mkdir libDir: %v", err)
	}
	sentinel := filepath.Join(libDir, "Movie.mkv")
	if err := os.WriteFile(sentinel, []byte("published"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	orphan := filepath.Join(ripsDir, ".disc-rip-999")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatalf("mkdir orphan: %v", err)
	}

	svc := New(Config{StagingDir: ripsDir, OutputDir: libDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	removed, errs := svc.CleanupStaleStaging()
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if removed != 1 {
		t.Fatalf("expected only unrelated orphan removed (1), got %d", removed)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("expected published library sentinel preserved, err=%v", err)
	}
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("expected unrelated orphan removed, err=%v", err)
	}

	// Also protect when StagingDir itself is nested under OutputDir as .disc-rip-<digits>.
	ripsDir2 := filepath.Join(t.TempDir(), "rips")
	nestedStaging := filepath.Join(ripsDir2, ".disc-rip-456")
	if err := os.MkdirAll(nestedStaging, 0o755); err != nil {
		t.Fatalf("mkdir nestedStaging: %v", err)
	}
	svc2 := New(Config{StagingDir: nestedStaging, OutputDir: ripsDir2}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc2.Shutdown()
	removed2, errs2 := svc2.CleanupStaleStaging()
	if len(errs2) != 0 || removed2 != 0 {
		t.Fatalf("expected nested StagingDir skipped (0 removed), got removed=%d errs=%v", removed2, errs2)
	}
	if _, err := os.Stat(nestedStaging); err != nil {
		t.Fatalf("expected nested StagingDir preserved, err=%v", err)
	}

	// Also protect when OutputDir is a not-yet-created leaf under a symlinked StagingDir alias.
	realRoot := filepath.Join(t.TempDir(), "real")
	aliasRoot := filepath.Join(t.TempDir(), "alias")
	if err := os.MkdirAll(filepath.Join(realRoot, ".disc-rip-789"), 0o755); err != nil {
		t.Fatalf("mkdir realRoot/.disc-rip-789: %v", err)
	}
	if err := os.Symlink(realRoot, aliasRoot); err != nil {
		t.Fatalf("symlink aliasRoot: %v", err)
	}
	nonExistentLib := filepath.Join(aliasRoot, ".disc-rip-789", "library")
	svc3 := New(Config{StagingDir: realRoot, OutputDir: nonExistentLib}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svc3.Shutdown()
	removed3, errs3 := svc3.CleanupStaleStaging()
	if len(errs3) != 0 || removed3 != 0 {
		t.Fatalf("expected symlink-aliased non-existent OutputDir ancestor preserved (0 removed), got removed=%d errs=%v", removed3, errs3)
	}
	if _, err := os.Stat(filepath.Join(realRoot, ".disc-rip-789")); err != nil {
		t.Fatalf("expected .disc-rip-789 preserved, err=%v", err)
	}
}

func TestTwoServicesSharingRootDoNotDeleteActiveRip(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux flock coordination test")
	}
	sharedRoot := t.TempDir()
	orphan := filepath.Join(sharedRoot, ".disc-rip-11111")
	if err := os.MkdirAll(orphan, 0o700); err != nil {
		t.Fatalf("mkdir orphan: %v", err)
	}

	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-shared", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
	}
	started := make(chan string, 1)
	release := make(chan struct{})
	mk := &pausedStagingMKV{started: started, release: release}

	svcA := New(Config{OutputDir: sharedRoot, StagingDir: sharedRoot, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svcA.Shutdown()
	svcB := New(Config{OutputDir: sharedRoot, StagingDir: sharedRoot, AutoEject: false}, dm, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
	defer svcB.Shutdown()
	// Disable /proc check on svcB so protection is exercised purely via createClaimedStagingDir + flock.
	svcB.isStagingInUseFn = func(string) bool { return false }

	if err := svcA.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svcA.Scan failed: %v", err)
	}
	if err := svcA.Extract(context.Background(), model.ExtractRequest{
		ScanID: svcA.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Shared Root Movie"}},
	}); err != nil {
		t.Fatalf("svcA.Extract failed: %v", err)
	}

	activeStaging := <-started

	// svcB sweeps the shared root while svcA is actively ripping.
	removed, errs := svcB.CleanupStaleStaging()
	if len(errs) != 0 {
		t.Fatalf("svcB.CleanupStaleStaging unexpected errors: %v", errs)
	}
	if removed != 1 {
		t.Fatalf("expected svcB to remove only the 1 orphan, got %d", removed)
	}
	if _, err := os.Stat(filepath.Join(activeStaging, "title_t00.mkv")); err != nil {
		t.Fatalf("expected svcA's active staging file preserved while ripping, err=%v", err)
	}

	// Allow svcA to finish; published movie must exist and staging must be cleaned up.
	close(release)
	if err := svcA.WaitWorkers(context.Background()); err != nil {
		t.Fatalf("svcA.WaitWorkers: %v", err)
	}
	if st := svcA.State(); st.Phase != "done" {
		t.Fatalf("expected svcA phase done, got %q (%s)", st.Phase, st.Message)
	}
	wantMovie := filepath.Join(sharedRoot, "Shared Root Movie", "Shared Root Movie.mkv")
	if _, err := os.Stat(wantMovie); err != nil {
		t.Fatalf("expected published movie at %s, err=%v", wantMovie, err)
	}
	if _, err := os.Lstat(activeStaging); !os.IsNotExist(err) {
		t.Fatalf("expected svcA staging dir removed after completion, err=%v", err)
	}
}

type pausedStagingMKV struct {
	started chan string
	release chan struct{}
}

func (m *pausedStagingMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return makemkv.InfoResult{
		Label:  "MOVIE",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 0, Seconds: 3600}},
	}, nil
}

func (m *pausedStagingMKV) ExtractMKV(ctx context.Context, _ string, _ int, staging string, _ makemkv.ProgressFunc) (string, error) {
	if err := os.WriteFile(filepath.Join(staging, "title_t00.mkv"), []byte("active-rip"), 0o644); err != nil {
		return "", err
	}
	m.started <- staging
	select {
	case <-m.release:
		return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestExtractCleansUpStagingOnSuccessFailureCancelShutdownAndRetriesPending(t *testing.T) {
	assertNoStagingDirs := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir %s: %v", dir, err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), stagingDirPrefix) {
				t.Fatalf("unexpected leftover staging dir %q in %s", e.Name(), dir)
			}
		}
	}

	t.Run("success removes staging dir", func(t *testing.T) {
		outDir := t.TempDir()
		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-s1", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
		}
		mk := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "MOVIE",
				Medium: "Blu-ray disc",
				Titles: []model.Title{{Number: 0, Seconds: 3600}},
			},
		}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Clean Movie"}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		if err := svc.WaitWorkers(context.Background()); err != nil {
			t.Fatalf("WaitWorkers: %v", err)
		}
		if st := svc.State(); st.Phase != "done" {
			t.Fatalf("expected done phase, got %q (%s)", st.Phase, st.Message)
		}
		assertNoStagingDirs(t, outDir)
	})

	t.Run("extraction failure removes staging dir with partial file", func(t *testing.T) {
		outDir := t.TempDir()
		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-s-fail", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
		}
		mk := &stagingWritingFailMKV{}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Failed Movie"}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		if err := svc.WaitWorkers(context.Background()); err != nil {
			t.Fatalf("WaitWorkers: %v", err)
		}
		if st := svc.State(); st.Phase != "error" || len(st.Progress.Failed) != 1 {
			t.Fatalf("expected error phase with 1 failed job, got phase=%q failed=%v", st.Phase, st.Progress.Failed)
		}
		assertNoStagingDirs(t, outDir)
	})

	t.Run("cancelled extraction removes staging dir created during rip", func(t *testing.T) {
		outDir := t.TempDir()
		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-s2", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
		}
		started := make(chan struct{})
		mk := &stagingWritingCancelMKV{started: started}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Cancel Movie"}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		<-started
		svc.Cancel()
		if err := svc.WaitWorkers(context.Background()); err != nil {
			t.Fatalf("WaitWorkers: %v", err)
		}
		assertNoStagingDirs(t, outDir)
	})

	t.Run("shutdown mid-extraction cleans up staging dir", func(t *testing.T) {
		outDir := t.TempDir()
		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-s-shut", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
		}
		started := make(chan struct{})
		mk := &stagingWritingCancelMKV{started: started}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Shutdown Movie"}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		<-started
		svc.Shutdown()
		assertNoStagingDirs(t, outDir)
	})

	t.Run("transient removal failure is logged and retried by watcher", func(t *testing.T) {
		outDir := t.TempDir()
		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-s3", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
		}
		mk := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "MOVIE",
				Medium: "Blu-ray disc",
				Titles: []model.Title{{Number: 0, Seconds: 3600}},
			},
		}
		svc := New(Config{OutputDir: outDir, AutoEject: false, AutoScan: false, PollInterval: 15 * time.Millisecond}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()

		// Keep removal failing until the test explicitly enables it before starting StartWatcher,
		// avoiding timing races with the outer Extract defer under -race scheduling jitter.
		var allowRemove atomic.Bool
		var mu sync.Mutex
		var seenPath string
		svc.removeStagingFn = func(p string) error {
			mu.Lock()
			seenPath = p
			mu.Unlock()
			if !allowRemove.Load() {
				return errors.New("simulated EBUSY")
			}
			return removeStagingDirOnce(p, stagingIdentity{})
		}

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Retry Movie"}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		if err := svc.WaitWorkers(context.Background()); err != nil {
			t.Fatalf("WaitWorkers: %v", err)
		}

		foundWarn := false
		for _, line := range svc.State().Logs {
			if strings.Contains(line, "failed to remove staging directory") {
				foundWarn = true
				break
			}
		}
		if !foundWarn {
			t.Fatalf("expected staging cleanup warning in logs, got %v", svc.State().Logs)
		}
		mu.Lock()
		stagingPath := seenPath
		mu.Unlock()
		if _, err := os.Stat(stagingPath); err != nil {
			t.Fatalf("expected staging dir to still exist before watcher retry, err=%v", err)
		}

		allowRemove.Store(true)
		watchCtx, watchCancel := context.WithCancel(context.Background())
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			svc.StartWatcher(watchCtx)
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Lstat(stagingPath); os.IsNotExist(err) {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		watchCancel()
		<-watchDone

		assertNoStagingDirs(t, outDir)
	})

	t.Run("non-transient permission error is evicted from pending cleanups", func(t *testing.T) {
		outDir := t.TempDir()
		svc := New(Config{OutputDir: outDir}, &fakeDriveManager{}, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()

		stuckDir := filepath.Join(outDir, ".disc-rip-70001")
		if err := os.MkdirAll(stuckDir, 0o700); err != nil {
			t.Fatalf("mkdir stuckDir: %v", err)
		}
		svc.removeStagingFn = func(string) error {
			return os.ErrPermission
		}
		svc.enqueuePendingCleanup(stuckDir, stagingIdentity{})

		if got := svc.RetryPendingCleanups(); got != 0 {
			t.Fatalf("expected 0 removed on permission error, got %d", got)
		}
		svc.mu.RLock()
		remaining := len(svc.pendingCleanups)
		svc.mu.RUnlock()
		if remaining != 0 {
			t.Fatalf("expected permission-denied path evicted from pendingCleanups, %d remaining", remaining)
		}
	})
}

type stagingWritingCancelMKV struct {
	started chan struct{}
}

func (m *stagingWritingCancelMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return makemkv.InfoResult{
		Label:  "MOVIE",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 0, Seconds: 3600}},
	}, nil
}

func (m *stagingWritingCancelMKV) ExtractMKV(ctx context.Context, _ string, _ int, staging string, _ makemkv.ProgressFunc) (string, error) {
	_ = os.WriteFile(filepath.Join(staging, "partial.mkv"), []byte("partial-data"), 0o644)
	close(m.started)
	<-ctx.Done()
	return "", ctx.Err()
}

type stagingWritingFailMKV struct{}

func (m *stagingWritingFailMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return makemkv.InfoResult{
		Label:  "MOVIE",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 0, Seconds: 3600}},
	}, nil
}

func (m *stagingWritingFailMKV) ExtractMKV(_ context.Context, _ string, _ int, staging string, _ makemkv.ProgressFunc) (string, error) {
	_ = os.WriteFile(filepath.Join(staging, "partial.mkv"), []byte("partial-data"), 0o644)
	return "", errors.New("simulated MakeMKV read error")
}
