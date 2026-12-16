package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

type fakeDriveManager struct {
	props   model.DriveProps
	ejected bool
}

func (f *fakeDriveManager) Detect(_ context.Context, _ string) (model.DriveProps, error) {
	return f.props, nil
}
func (f *fakeDriveManager) DriveStatus(_ string) (int, error) { return 4, nil }
func (f *fakeDriveManager) DiskSeq(_ string) (string, error)  { return f.props.DiskSeq, nil }
func (f *fakeDriveManager) CheckBusy(_ string) error          { return nil }
func (f *fakeDriveManager) RefreshAfterEvent(_ context.Context, _, _, _ string) (*model.DriveProps, error) {
	return nil, nil
}
func (f *fakeDriveManager) Eject(_ context.Context, _ string) error {
	f.ejected = true
	return nil
}

type fakeMKV struct {
	info makemkv.InfoResult
}

func (f *fakeMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return f.info, nil
}
func (f *fakeMKV) ExtractMKV(_ context.Context, _ string, titleIdx int, staging string, onProgress makemkv.ProgressFunc) (string, error) {
	if onProgress != nil {
		onProgress(50, 50, "Saving to MKV file")
		onProgress(100, 100, "Saving to MKV file")
	}
	outFile := filepath.Join(staging, "title_t00.mkv")
	if err := os.WriteFile(outFile, []byte("mock-mkv-data"), 0o644); err != nil {
		return "", err
	}
	return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
}

type fakeCatalog struct {
	nodes []catalog.MediaNode
}

func (f *fakeCatalog) Lookup(_ context.Context, _ string, _ bool) ([]catalog.MediaNode, string, error) {
	return f.nodes, "live", nil
}

type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, _ string, _ model.Title) error { return nil }

func TestScanRelookupAndExtractEndToEnd(t *testing.T) {
	outDir := t.TempDir()
	dm := &fakeDriveManager{
		props: model.DriveProps{
			Device:   "/dev/sr1",
			DiskSeq:  "42",
			FSUUID:   "abc123",
			FSLabel:  "HOUSE_OF_THE_DRAGON_S2_D2", // Studio typo S2 on Season 3 Disc 2!
			IsBluRay: true,
			HasMedia: true,
		},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:    "House of the Dragon The Complete Third Season: Disc 2",
			AltLabel: "HOUSE_OF_THE_DRAGON_S2_D2",
			Medium:   "Blu-ray disc",
			Titles: []model.Title{
				{Number: 4, Seconds: 3382, Source: "00901.mpls"},
				{Number: 8, Seconds: 3689, Source: "00902.mpls"},
			},
		},
	}
	cat := &fakeCatalog{
		nodes: []catalog.MediaNode{{
			Title: "House of the Dragon",
			Releases: []catalog.ReleaseNode{{
				Discs: []catalog.DiscNode{{
					Titles: []catalog.EntryNode{
						{Duration: "0:56:24", Item: &catalog.ItemNode{Type: "Episode", Title: "Rhaenyra Triumphant", Season: "3", Episode: "3"}},
						{Duration: "1:01:30", Item: &catalog.ItemNode{Type: "Episode", Title: "Tumbleton", Season: "3", Episode: "4"}},
					},
				}},
			}},
		}},
	}

	svc := New(Config{
		OutputDir: outDir,
		AutoScan:  false,
		AutoEject: true,
	}, dm, mk, cat, fakeVerifier{})

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	st := svc.State()
	if st.Phase != "ready" || st.Scan == nil || st.Scan.Season != 3 {
		t.Fatalf("expected ready Season 3 scan, got phase=%q scan=%+v", st.Phase, st.Scan)
	}
	if len(st.Scan.Suggestions) != 2 || !st.Scan.Suggestions[0].Selected || !st.Scan.Suggestions[1].Selected {
		t.Fatalf("expected both episodes pre-selected, got %+v", st.Scan.Suggestions)
	}

	// User corrects an episode title and extracts both.
	err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: st.Scan.ScanID,
		Items: []model.ExtractItem{
			{TitleNumber: 4, Kind: "Episode", Media: "House of the Dragon", Season: "3", Episode: "3", EpisodeTitle: "Rhaenyra Triumphant"},
			{TitleNumber: 8, Kind: "Episode", Media: "House of the Dragon", Season: "3", Episode: "4", EpisodeTitle: "Tumbleton (Corrected)"},
		},
	})
	if err != nil {
		t.Fatalf("Extract failed to start: %v", err)
	}

	// Wait for async extraction to finish.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur := svc.State()
		if cur.Phase == "done" {
			break
		}
		if cur.Phase == "error" {
			t.Fatalf("extraction errored: %s", cur.Message)
		}
		time.Sleep(20 * time.Millisecond)
	}
	final := svc.State()
	if final.Phase != "done" || len(final.Progress.Completed) != 2 {
		t.Fatalf("expected done with 2 completed, got %+v", final)
	}
	if !dm.ejected {
		t.Fatal("expected auto-eject after successful extraction")
	}
	wantFile := filepath.Join(outDir, "House of the Dragon", "Season 03", "House of the Dragon - S03e04 - Tumbleton (Corrected).mkv")
	if _, err := os.Stat(wantFile); err != nil {
		t.Fatalf("expected published file %s: %v", wantFile, err)
	}
}

func TestStateCloneDeepCopyAndConcurrentExtractReads(t *testing.T) {
	outDir := t.TempDir()
	dm := &fakeDriveManager{
		props: model.DriveProps{
			Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-race", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true,
		},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "Movie",
			Medium: "Blu-ray disc",
			Titles: []model.Title{
				{Number: 1, Seconds: 3600, Source: "00001.mpls"},
				{Number: 2, Seconds: 3700, Source: "00002.mpls"},
			},
		},
	}
	svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	snap := svc.State()
	snap.Scan.Suggestions[0].Selected = true
	snap.Scan.Suggestions[0].Exists = true
	if svc.State().Scan.Suggestions[0].Exists {
		t.Fatal("mutating cloned State().Scan leaked into Service internal state")
	}

	stopRead := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopRead:
				return
			default:
				_, _ = json.Marshal(svc.State())
			}
		}
	}()

	err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: snap.Scan.ScanID,
		Items: []model.ExtractItem{
			{TitleNumber: 1, Kind: "MainMovie", Media: "Movie One"},
			{TitleNumber: 2, Kind: "MainMovie", Media: "Movie Two"},
		},
	})
	if err != nil {
		close(stopRead)
		wg.Wait()
		t.Fatalf("Extract failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if svc.State().Phase == "done" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stopRead)
	wg.Wait()
	if svc.State().Phase != "done" {
		t.Fatalf("expected done, got %s", svc.State().Phase)
	}
}

type blockingServiceMKV struct {
	infoStarted    chan struct{}
	infoRelease    chan struct{}
	extractStarted chan struct{}
}

func (b *blockingServiceMKV) Info(ctx context.Context, _ string) (makemkv.InfoResult, error) {
	if b.infoStarted != nil {
		close(b.infoStarted)
	}
	if b.infoRelease != nil {
		select {
		case <-b.infoRelease:
		case <-ctx.Done():
			return makemkv.InfoResult{}, ctx.Err()
		}
	}
	return makemkv.InfoResult{
		Label:  "Movie",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 1, Seconds: 3600}},
	}, nil
}

func (b *blockingServiceMKV) ExtractMKV(ctx context.Context, _ string, _ int, _ string, _ makemkv.ProgressFunc) (string, error) {
	if b.extractStarted != nil {
		close(b.extractStarted)
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestEjectBlockedDuringScanAndShutdownCancelsExtract(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u1", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
	}
	mk := &blockingServiceMKV{
		infoStarted:    make(chan struct{}),
		infoRelease:    make(chan struct{}),
		extractStarted: make(chan struct{}),
	}
	svc := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.StartScan(""); err != nil {
		t.Fatalf("StartScan failed: %v", err)
	}
	<-mk.infoStarted
	if err := svc.Eject(context.Background()); err == nil {
		t.Fatal("expected Eject to be rejected while scanning")
	}
	close(mk.infoRelease)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if svc.State().Phase == "ready" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if svc.State().Phase != "ready" {
		t.Fatalf("expected ready, got %s", svc.State().Phase)
	}

	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 1, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("Extract start failed: %v", err)
	}
	<-mk.extractStarted
	svc.Shutdown()

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if svc.State().Phase == "error" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected Shutdown to cancel extraction, phase=%s", svc.State().Phase)
}

type blockingCatalog struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingCatalog) Lookup(ctx context.Context, _ string, _ bool) ([]catalog.MediaNode, string, error) {
	close(b.started)
	select {
	case <-b.release:
		return nil, "live", nil
	case <-ctx.Done():
		return nil, "error", ctx.Err()
	}
}

func TestRelookupRejectsStaleUpdateAfterEject(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u1", FSLabel: "SHOW", IsBluRay: true, HasMedia: true},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "SHOW",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 1, Seconds: 3000}},
		},
	}
	svc := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}

	bc := &blockingCatalog{started: make(chan struct{}), release: make(chan struct{})}
	svc.catalog = bc

	errCh := make(chan error, 1)
	go func() {
		errCh <- svc.Relookup(context.Background(), "Other Show", 2)
	}()
	<-bc.started

	if err := svc.Eject(context.Background()); err != nil {
		t.Fatalf("Eject failed: %v", err)
	}
	close(bc.release)

	if err := <-errCh; err == nil {
		t.Fatal("expected Relookup to reject stale result after disc was ejected")
	}
	if svc.State().Scan != nil {
		t.Fatal("expected Scan to remain nil after eject")
	}
}

func TestEmptyCatalogReportsNoneAndAutoEjectKeepsDonePhase(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-empty", FSLabel: "UNKNOWN_DISC", IsBluRay: true, HasMedia: true},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "UNKNOWN_DISC",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3600}},
		},
	}
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: true}, dm, mk, &fakeCatalog{nodes: nil}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	st := svc.State()
	if st.Scan == nil || st.Scan.CatalogSource != "none" {
		t.Fatalf("expected CatalogSource=none for empty lookup, got %+v", st.Scan)
	}
	if len(st.Scan.Suggestions) != 1 || st.Scan.Suggestions[0].Title.Number != 0 {
		t.Fatalf("expected Title #0 preserved in suggestions, got %+v", st.Scan.Suggestions)
	}

	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: st.Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Unknown Movie"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if svc.State().Phase == "done" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	final := svc.State()
	if final.Phase != "done" || final.Scan != nil {
		t.Fatalf("expected done phase with Scan cleared after auto-eject, got phase=%q scan=%+v", final.Phase, final.Scan)
	}
}

type blockingEjectDrive struct {
	fakeDriveManager
	detectErr    error
	ejectStarted chan struct{}
	ejectRelease chan struct{}
}

func (b *blockingEjectDrive) Detect(ctx context.Context, req string) (model.DriveProps, error) {
	if b.detectErr != nil {
		return model.DriveProps{}, b.detectErr
	}
	return b.fakeDriveManager.Detect(ctx, req)
}

func (b *blockingEjectDrive) Eject(_ context.Context, _ string) error {
	if b.ejectStarted != nil {
		close(b.ejectStarted)
	}
	if b.ejectRelease != nil {
		<-b.ejectRelease
	}
	return nil
}

func TestStaleScanIDFailedRescanAndEjectExclusion(t *testing.T) {
	dm := &blockingEjectDrive{
		fakeDriveManager: fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-1", FSLabel: "DISC1", IsBluRay: true, HasMedia: true},
		},
		ejectStarted: make(chan struct{}),
		ejectRelease: make(chan struct{}),
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "DISC1",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3600}},
		},
	}
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("initial Scan failed: %v", err)
	}
	origScanID := svc.State().Scan.ScanID

	// 1. Stale or missing ScanID must be rejected.
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: origScanID + "-stale",
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Wrong Disc"}},
	}); err == nil {
		t.Fatal("expected stale ScanID to be rejected")
	}

	// 2. Concurrent Eject reserves drive against StartScan and Extract.
	ejectErr := make(chan error, 1)
	go func() { ejectErr <- svc.Eject(context.Background()) }()
	<-dm.ejectStarted
	if err := svc.StartScan(""); err == nil {
		t.Fatal("expected StartScan to be rejected during Eject")
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: origScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err == nil {
		t.Fatal("expected Extract to be rejected during Eject")
	}
	close(dm.ejectRelease)
	if err := <-ejectErr; err != nil {
		t.Fatalf("Eject failed: %v", err)
	}

	// 3. Re-scan, then trigger a failed replacement scan: obsolete scan must be cleared.
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("second Scan failed: %v", err)
	}
	secondScanID := svc.State().Scan.ScanID
	dm.detectErr = errors.New("drive read error")
	if err := svc.Scan(context.Background(), ""); err == nil {
		t.Fatal("expected replacement Scan to fail")
	}
	if svc.State().Scan != nil {
		t.Fatal("expected obsolete Scan to be cleared after failed replacement scan")
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: secondScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Obsolete"}},
	}); err == nil {
		t.Fatal("expected Extract to fail after obsolete scan was cleared")
	}
}

type progressProbeMKV struct {
	info makemkv.InfoResult
	seen float64
}

func (p *progressProbeMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return p.info, nil
}
func (p *progressProbeMKV) ExtractMKV(_ context.Context, _ string, _ int, staging string, onProgress makemkv.ProgressFunc) (string, error) {
	if onProgress != nil {
		// Current=90%, Total=25% — service must track Total (25%), not Current (90%).
		onProgress(90, 25, "Saving to MKV file")
	}
	_ = os.WriteFile(filepath.Join(staging, "t.mkv"), []byte("ok"), 0o644)
	return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
}

func TestProgressUsesTotalAndUpdatesConfirmedNaming(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-prog", FSLabel: "SHOW", IsBluRay: true, HasMedia: true},
	}
	mk := &progressProbeMKV{
		info: makemkv.InfoResult{
			Label:  "SHOW",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3000}},
		},
	}
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	ch, unsub := svc.Subscribe()
	defer unsub()

	st := svc.State()
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: st.Scan.ScanID,
		Items: []model.ExtractItem{{
			TitleNumber: 0, Kind: "Episode", Media: "Custom Show", Season: "2", Episode: "5", EpisodeTitle: "Edited Name",
		}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	sawTotal25 := false
	deadline := time.After(3 * time.Second)
	for {
		select {
		case snap := <-ch:
			if snap.Progress.Active && snap.Progress.TitlePercent == 25 && snap.Progress.TotalPercent == 25 {
				sawTotal25 = true
			}
			if snap.Phase == "done" {
				if !sawTotal25 {
					t.Fatal("expected progress to use MakeMKV totalPct (25), not curPct (90)")
				}
				if snap.Scan == nil || len(snap.Scan.Suggestions) != 1 {
					t.Fatalf("unexpected scan after non-eject extract: %+v", snap.Scan)
				}
				sg := snap.Scan.Suggestions[0]
				if !sg.Exists || sg.EpisodeTitle != "Edited Name" || sg.PlexPath != filepath.Join("Custom Show", "Season 02", "Custom Show - S02e05 - Edited Name.mkv") {
					t.Fatalf("expected suggestion updated to confirmed path/naming, got %+v", sg)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for extraction completion")
		}
	}
}

func TestScanIDUniqueAcrossRestartAndShutdownWaitsForCleanup(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-r1", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "MOVIE",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3600}},
		},
	}
	svc1 := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc1.Shutdown()
	if err := svc1.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svc1.Scan failed: %v", err)
	}
	id1 := svc1.State().Scan.ScanID

	// Second fresh service instance (simulating restart) must mint a distinct ScanID.
	svc2 := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc2.Shutdown()
	if err := svc2.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svc2.Scan failed: %v", err)
	}
	id2 := svc2.State().Scan.ScanID
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("expected unique ScanIDs across restarts, got id1=%q id2=%q", id1, id2)
	}
	if err := svc2.Extract(context.Background(), model.ExtractRequest{
		ScanID: id1,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Stale"}},
	}); err == nil {
		t.Fatal("expected svc2 to reject ScanID from prior service instance")
	}

	// Shutdown must wait until an active extraction worker finishes its cleanup.
	cleanupDone := false
	var cleanupMu sync.Mutex
	bmk := &cleanupTrackingMKV{
		started: make(chan struct{}),
		onCancel: func() {
			time.Sleep(40 * time.Millisecond)
			cleanupMu.Lock()
			cleanupDone = true
			cleanupMu.Unlock()
		},
	}
	svc3 := New(Config{OutputDir: t.TempDir()}, dm, bmk, &fakeCatalog{}, fakeVerifier{})
	if err := svc3.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svc3.Scan failed: %v", err)
	}
	if err := svc3.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc3.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("svc3.Extract failed: %v", err)
	}
	<-bmk.started
	svc3.Shutdown()
	cleanupMu.Lock()
	done := cleanupDone
	cleanupMu.Unlock()
	if !done {
		t.Fatal("Shutdown returned before extraction worker completed cleanup")
	}
}

type cleanupTrackingMKV struct {
	started  chan struct{}
	onCancel func()
}

func (c *cleanupTrackingMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return makemkv.InfoResult{
		Label:  "MOVIE",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 0, Seconds: 3600}},
	}, nil
}

func (c *cleanupTrackingMKV) ExtractMKV(ctx context.Context, _ string, _ int, _ string, _ makemkv.ProgressFunc) (string, error) {
	close(c.started)
	<-ctx.Done()
	if c.onCancel != nil {
		c.onCancel()
	}
	return "", ctx.Err()
}

func TestWatcherInvalidatesObsoleteScanWhenAutoScanDisabled(t *testing.T) {
	var mu sync.Mutex
	curProps := model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "disc-a", FSLabel: "DISC_A", IsBluRay: true, HasMedia: true}
	dm := &swappableDrive{
		get: func() (model.DriveProps, error) {
			mu.Lock()
			defer mu.Unlock()
			return curProps, nil
		},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "DISC_A",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3600}},
		},
	}
	svc := New(Config{OutputDir: t.TempDir(), AutoScan: false, PollInterval: 15 * time.Millisecond}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("initial Scan failed: %v", err)
	}
	if svc.State().Scan == nil {
		t.Fatal("expected Scan populated")
	}

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	go svc.StartWatcher(watchCtx)

	// Swap to Disc B while autoScan is disabled.
	mu.Lock()
	curProps = model.DriveProps{Device: "/dev/sr0", DiskSeq: "2", FSUUID: "disc-b", FSLabel: "DISC_B", IsBluRay: true, HasMedia: true}
	mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := svc.State()
		if st.Scan == nil && st.Phase == "idle" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected watcher to clear obsolete scan on disc swap with autoScan=false, got phase=%q scan=%+v", svc.State().Phase, svc.State().Scan)
}

type swappableDrive struct {
	fakeDriveManager
	get func() (model.DriveProps, error)
}

func (s *swappableDrive) Detect(_ context.Context, _ string) (model.DriveProps, error) {
	return s.get()
}

func TestStateRevisionStrictlyMonotonicAcrossRelookup(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-rev", FSLabel: "SHOW", IsBluRay: true, HasMedia: true},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "SHOW",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3000}},
		},
	}
	svc := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	ch, unsub := svc.Subscribe()
	defer unsub()
	initial := <-ch
	if initial.InstanceID == "" || initial.Revision == 0 {
		t.Fatalf("expected non-empty InstanceID and Revision > 0, got %+v", initial)
	}

	if err := svc.Relookup(context.Background(), "Updated Show", 1); err != nil {
		t.Fatalf("Relookup failed: %v", err)
	}
	// Drain the pre-lookup log frame and the final lookup frame; revisions must strictly increase.
	prevRev := initial.Revision
	finalRev := svc.State().Revision
	if finalRev <= prevRev+1 {
		t.Fatalf("expected at least 2 revision increments during Relookup, initial=%d final=%d", prevRev, finalRev)
	}
	for len(ch) > 0 {
		ev := <-ch
		if ev.InstanceID != initial.InstanceID {
			t.Fatalf("unexpected InstanceID change: %q != %q", ev.InstanceID, initial.InstanceID)
		}
		if ev.Revision <= prevRev {
			t.Fatalf("non-monotonic SSE revision: %d <= %d", ev.Revision, prevRev)
		}
		prevRev = ev.Revision
	}
	if prevRev != finalRev {
		t.Fatalf("last SSE revision %d != State().Revision %d", prevRev, finalRev)
	}
}

func TestWatcherStalePollDoesNotClearFreshManualScan(t *testing.T) {
	propsA := model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "disc-1", FSLabel: "MOVIE_A", IsBluRay: true, HasMedia: true}
	propsB := model.DriveProps{Device: "/dev/sr0", DiskSeq: "2", FSUUID: "disc-2", FSLabel: "MOVIE_B", IsBluRay: true, HasMedia: true}

	type testCase struct {
		name      string
		autoScan  bool
		seedFirst bool
		staleErr  error
	}
	cases := []testCase{
		{name: "manual-mode-stale-disc", autoScan: false, seedFirst: false, staleErr: nil},
		{name: "manual-mode-stale-nodisc", autoScan: false, seedFirst: true, staleErr: errors.New("no disc")},
		{name: "auto-mode-stale-disc", autoScan: true, seedFirst: false, staleErr: nil},
		{name: "auto-mode-stale-nodisc", autoScan: true, seedFirst: true, staleErr: errors.New("no disc")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probeStarted := make(chan struct{})
			probeRelease := make(chan struct{})
			var mu sync.Mutex
			blockWatcher := false
			dm := &swappableDrive{
				get: func() (model.DriveProps, error) {
					mu.Lock()
					shouldBlock := blockWatcher
					if shouldBlock {
						blockWatcher = false
					}
					mu.Unlock()
					if shouldBlock {
						close(probeStarted)
						<-probeRelease
						if tc.staleErr != nil {
							return model.DriveProps{}, tc.staleErr
						}
						return propsA, nil
					}
					return propsB, nil
				},
			}
			mk := &fakeMKV{
				info: makemkv.InfoResult{
					Label:  "MOVIE_B",
					Medium: "Blu-ray disc",
					Titles: []model.Title{{Number: 0, Seconds: 3600}},
				},
			}
			svc := New(Config{OutputDir: t.TempDir(), AutoScan: tc.autoScan, PollInterval: time.Hour}, dm, mk, &fakeCatalog{}, fakeVerifier{})
			defer svc.Shutdown()

			if tc.seedFirst {
				// Seed lastSeenKey so the watcher's no-disc branch would fire if not guarded by scanSeq/activeOpID.
				if err := svc.Scan(context.Background(), ""); err != nil {
					t.Fatalf("seed Scan failed: %v", err)
				}
			}

			mu.Lock()
			blockWatcher = true
			mu.Unlock()

			watchCtx, stopWatch := context.WithCancel(context.Background())
			watchDone := make(chan struct{})
			go func() {
				defer close(watchDone)
				svc.StartWatcher(watchCtx)
			}()

			// Wait until watcher's Detect() is in flight, then run and finish a fresh manual Scan.
			<-probeStarted
			if err := svc.Scan(context.Background(), ""); err != nil {
				t.Fatalf("manual Scan failed: %v", err)
			}
			freshID := svc.State().Scan.ScanID

			// Release the stale Detect() poll, then cancel watcher cleanly and wait for exit.
			close(probeRelease)
			time.Sleep(25 * time.Millisecond)
			stopWatch()
			<-watchDone

			st := svc.State()
			if st.Phase != "ready" || st.Scan == nil || st.Scan.ScanID != freshID {
				t.Fatalf("%s: older watcher poll clobbered fresh manual scan: phase=%q scan=%+v", tc.name, st.Phase, st.Scan)
			}
		})
	}
}

func TestRelookupRejectedAfterConcurrentExtractionWithoutAutoEject(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-ov", FSLabel: "SHOW", IsBluRay: true, HasMedia: true},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "SHOW",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3000}},
		},
	}
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	scanID := svc.State().Scan.ScanID

	bc := &blockingCatalog{started: make(chan struct{}), release: make(chan struct{})}
	svc.catalog = bc
	relookupErr := make(chan error, 1)
	go func() {
		relookupErr <- svc.Relookup(context.Background(), "Show", 1)
	}()
	<-bc.started

	// Complete a non-ejecting extraction with user-edited naming while Relookup is in flight.
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: scanID,
		Items: []model.ExtractItem{{
			TitleNumber: 0, Kind: "Episode", Media: "Edited Show", Season: "1", Episode: "1", EpisodeTitle: "Saved Title",
		}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if svc.State().Phase == "done" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if svc.State().Phase != "done" {
		t.Fatalf("expected extraction done, got %q", svc.State().Phase)
	}

	// Release the pending Relookup; it must fail instead of overwriting the confirmed extraction state.
	close(bc.release)
	if err := <-relookupErr; err == nil {
		t.Fatal("expected Relookup overlapping completed extraction to be rejected")
	}
	st := svc.State()
	if st.Scan == nil || !st.Scan.Suggestions[0].Exists || st.Scan.Suggestions[0].EpisodeTitle != "Saved Title" {
		t.Fatalf("Relookup clobbered confirmed extraction state: %+v", st.Scan)
	}
}

func TestWaitWorkersRespectsDeadline(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-blk", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
	}
	unblock := make(chan struct{})
	defer close(unblock)
	bmk := &cleanupTrackingMKV{
		started: make(chan struct{}),
		onCancel: func() {
			<-unblock // simulate blocked I/O that ignores context cancellation
		},
	}
	svc := New(Config{OutputDir: t.TempDir()}, dm, bmk, &fakeCatalog{}, fakeVerifier{})
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	<-bmk.started

	svc.BeginShutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := svc.WaitWorkers(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected WaitWorkers to return context.DeadlineExceeded, got %v", err)
	}
}
