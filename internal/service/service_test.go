package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/drive"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
	"gitlab.durp.info/durfy/apps/autoripper/internal/notify"
)

type fakeDriveManager struct {
	props   model.DriveProps
	ejected bool
}

func (f *fakeDriveManager) Detect(_ context.Context, _ string) (model.DriveProps, error) {
	return f.props, nil
}
func (f *fakeDriveManager) CheckBusy(_ string) error { return nil }
func (f *fakeDriveManager) RefreshAfterEvent(_ context.Context, _, _, _ string) (*model.DriveProps, error) {
	return nil, nil
}
func (f *fakeDriveManager) Eject(_ context.Context, _ string) error {
	f.ejected = true
	return nil
}

type fakeMKV struct {
	indices []int
	info    makemkv.InfoResult
}

func (f *fakeMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return f.info, nil
}
func (f *fakeMKV) ExtractMKV(_ context.Context, _ string, titleIdx int, staging string, onProgress makemkv.ProgressFunc) (string, error) {
	f.indices = append(f.indices, titleIdx)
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
	cat := &fakeEpisodeFallbackCatalog{
		primaryNodes: []catalog.MediaNode{{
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
		AutoEject: true,
	}, dm, mk, cat, fakeVerifier{})
	defer svc.Shutdown()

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

	const query = "House of the Dragon (2022)"
	if err := svc.Relookup(context.Background(), query, 3); err != nil {
		t.Fatalf("Relookup: %v", err)
	}
	updated := svc.State().Scan
	if cat.primaryQuery != query || cat.byID || updated.ScanID == st.Scan.ScanID || updated.QueryTitle != query || updated.Season != 3 {
		t.Fatalf("expected a fresh Season 3 title lookup, got query=%q byID=%v scan=%+v", cat.primaryQuery, cat.byID, updated)
	}

	err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: updated.ScanID,
		Items: []model.ExtractItem{
			{TitleNumber: 4, Kind: "Episode", Media: "House of the Dragon", Season: "3", Episode: "3", EpisodeTitle: "Rhaenyra Triumphant"},
			{TitleNumber: 8, Kind: "Episode", Media: "House of the Dragon", Season: "3", Episode: "4", EpisodeTitle: "Tumbleton (Corrected)"},
		},
	})
	if err != nil {
		t.Fatalf("Extract failed to start: %v", err)
	}

	final := waitForPhase(t, svc, "done")
	if len(final.Progress.Completed) != 2 {
		t.Fatalf("expected done with 2 completed, got %+v", final)
	}
	if !slices.Equal(mk.indices, []int{4, 8}) {
		t.Fatalf("expected Blu-ray indices [4 8], got %v", mk.indices)
	}
	if !dm.ejected {
		t.Fatal("expected auto-eject after successful extraction")
	}
	wantFile := filepath.Join(outDir, "House of the Dragon", "Season 03", "House of the Dragon - S03e04 - Tumbleton (Corrected).mkv")
	if _, err := os.Stat(wantFile); err != nil {
		t.Fatalf("expected published file %s: %v", wantFile, err)
	}
}

func TestExtractPhysicalDVDAlias(t *testing.T) {
	dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", IsDVD: true, HasMedia: true}}
	mk := &fakeMKV{info: makemkv.InfoResult{Titles: []model.Title{
		{Number: 0, Source: "01", Seconds: 1309},
		{Number: 4, Source: "05", Seconds: 1309},
	}}}
	svc := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	svc.SetDVDReader(func(string) ([]model.Title, error) {
		return []model.Title{
			{Number: 1, Source: "01", Seconds: 1309, Parts: []uint64{100, 200}, CellSig: "vts01:1-2"},
			{Number: 5, Source: "05", Seconds: 1309, Parts: []uint64{100, 200}, CellSig: "vts01:1-2"},
		}, nil
	})
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	scan := svc.State().Scan
	if !scan.NativeDVD || len(scan.Titles) != 1 || !slices.Equal(scan.Titles[0].Aliases, []int{1, 5}) {
		t.Fatalf("expected physical aliases [1 5], got %+v", scan)
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 5, Kind: "MainMovie", Media: "Alias"}},
	}); err != nil {
		t.Fatal(err)
	}
	if st := waitForPhase(t, svc, "done"); !slices.Equal(mk.indices, []int{4}) {
		t.Fatalf("physical title 5 should extract MakeMKV index 4, got %v (%s)", mk.indices, st.Message)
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
	snap.Scan.Suggestions[0].Exists = true
	if svc.State().Scan.Suggestions[0].Exists {
		t.Fatal("mutating cloned State().Scan leaked into Service internal state")
	}

	stopRead := make(chan struct{})
	readerDone := make(chan struct{})
	defer func() {
		close(stopRead)
		await(t, readerDone)
	}()
	go func() {
		defer close(readerDone)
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
		t.Fatalf("Extract failed: %v", err)
	}
	waitForPhase(t, svc, "done")
}

func waitForPhase(t *testing.T, svc *Service, phase string) model.AppState {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.WaitWorkers(ctx); err != nil {
		t.Fatalf("waiting for %s: %v", phase, err)
	}
	st := svc.State()
	if st.Phase != phase {
		t.Fatalf("expected %s, got %s (%s)", phase, st.Phase, st.Message)
	}
	return st
}

func waitForReadError(t *testing.T, svc *Service) model.AppState {
	t.Helper()
	st := waitForPhase(t, svc, "error")
	if len(st.Progress.Failed) != 1 || !strings.Contains(st.Progress.Failed[0], "optical read error on scratched sector") {
		t.Fatalf("expected a single simulated read failure, got %+v", st.Progress)
	}
	return st
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for test signal")
		var zero T
		return zero
	}
}

// The returned join can also run on early test failure. Release the fake before waiting.
func startBlocked(t *testing.T, release chan struct{}, run func() error) func() error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- run() }()
	// Once.Do also marks the join complete if await calls t.Fatal on timeout.
	var once sync.Once
	var err error
	return func() error {
		once.Do(func() {
			close(release)
			err = await(t, result)
		})
		return err
	}
}

type blockingServiceMKV struct {
	infoStarted    chan struct{}
	infoRelease    chan struct{}
	extractStarted chan struct{}
}

func (b *blockingServiceMKV) Info(ctx context.Context, _ string) (makemkv.InfoResult, error) {
	close(b.infoStarted)
	select {
	case <-b.infoRelease:
	case <-ctx.Done():
		return makemkv.InfoResult{}, ctx.Err()
	}
	return makemkv.InfoResult{
		Label:  "Movie",
		Medium: "Blu-ray disc",
		Titles: []model.Title{{Number: 1, Seconds: 3600}},
	}, nil
}

func (b *blockingServiceMKV) ExtractMKV(ctx context.Context, _ string, _ int, _ string, _ makemkv.ProgressFunc) (string, error) {
	close(b.extractStarted)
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
	await(t, mk.infoStarted)
	if err := svc.Eject(context.Background()); err == nil {
		t.Fatal("expected Eject to be rejected while scanning")
	}
	close(mk.infoRelease)

	waitForPhase(t, svc, "ready")

	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 1, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("Extract start failed: %v", err)
	}
	await(t, mk.extractStarted)
	svc.Shutdown()

	if st := svc.State(); st.Phase != "error" || !strings.Contains(st.Message, "cancelled") {
		t.Fatalf("expected Shutdown to cancel extraction, got %s (%s)", st.Phase, st.Message)
	}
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

	finish := startBlocked(t, bc.release, func() error {
		return svc.Relookup(context.Background(), "Other Show", 2)
	})
	defer finish()
	await(t, bc.started)

	if err := svc.Eject(context.Background()); err != nil {
		t.Fatalf("Eject failed: %v", err)
	}

	if err := finish(); err == nil {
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
	final := waitForPhase(t, svc, "done")
	if final.Scan != nil {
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
	close(b.ejectStarted)
	<-b.ejectRelease // Simulate a successful eject even if cancelled in flight.
	b.ejected = true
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
	finish := startBlocked(t, dm.ejectRelease, func() error { return svc.Eject(context.Background()) })
	defer finish()
	await(t, dm.ejectStarted)
	if err := svc.StartScan(""); err == nil {
		t.Fatal("expected StartScan to be rejected during Eject")
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: origScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err == nil {
		t.Fatal("expected Extract to be rejected during Eject")
	}
	if err := finish(); err != nil {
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
	fakeMKV
	resume chan struct{}
}

func (p *progressProbeMKV) ExtractMKV(ctx context.Context, dev string, idx int, staging string, onProgress makemkv.ProgressFunc) (string, error) {
	onProgress(90, 25, "Saving to MKV file")
	// Hold each job until the subscriber observes the frame, even when the worker is faster.
	select {
	case <-p.resume:
		return p.fakeMKV.ExtractMKV(ctx, dev, idx, staging, nil)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestProgressUsesTotalAndUpdatesConfirmedNaming(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-prog", FSLabel: "SHOW", IsBluRay: true, HasMedia: true},
	}
	mk := &progressProbeMKV{
		fakeMKV: fakeMKV{info: makemkv.InfoResult{
			Label: "SHOW", Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3000}, {Number: 1, Seconds: 3100}},
		}},
		resume: make(chan struct{}, 1),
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
		Items: []model.ExtractItem{
			{TitleNumber: 0, Kind: "Episode", Media: "Custom Show", Season: "2", Episode: "5", EpisodeTitle: "Edited Name"},
			{TitleNumber: 1, Kind: "Episode", Media: "Custom Show", Season: "2", Episode: "6", EpisodeTitle: "Next"},
		},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	deadline := time.After(3 * time.Second)
	var seen int
	for {
		select {
		case snap := <-ch:
			p := snap.Progress
			if p.Active && p.TitlePercent > 0 && p.TitlePercent < 100 && p.CurrentIndex == seen+1 {
				if seen >= 2 || p.TitlePercent != 25 || p.TotalPercent != []float64{12.5, 62.5}[seen] {
					t.Fatalf("unexpected aggregate progress: %+v", p)
				}
				seen++
				mk.resume <- struct{}{}
			}
			if snap.Phase == "done" {
				if seen != 2 || p.TotalPercent != 100 || len(p.Completed) != 2 {
					t.Fatalf("observed %d progress updates, final progress %+v", seen, p)
				}
				if snap.Scan == nil || len(snap.Scan.Suggestions) != 2 {
					t.Fatalf("unexpected scan after non-eject extract: %+v", snap.Scan)
				}
				sg := snap.Scan.Suggestions[0]
				if !sg.Exists || sg.EpisodeTitle != "Edited Name" || sg.PlexPath != filepath.Join("Custom Show", "Season 02", "Custom Show - S02e05 - Edited Name.mkv") {
					t.Fatalf("expected suggestion updated to confirmed path/naming, got %+v", sg)
				}
				return
			}
		case <-deadline:
			t.Fatalf("expected MakeMKV total 25%% across two jobs, got %+v", svc.State().Progress)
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
	defer svc3.Shutdown()
	if err := svc3.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svc3.Scan failed: %v", err)
	}
	if err := svc3.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc3.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("svc3.Extract failed: %v", err)
	}
	await(t, bmk.started)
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

func startWatcher(t *testing.T, svc *Service) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.StartWatcher(ctx)
	}()
	return func() {
		cancel()
		await(t, done)
	}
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

	stopWatch := startWatcher(t, svc)
	defer stopWatch()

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
	initial := await(t, ch)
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
			t.Fatalf("non-monotonic subscriber revision: %d <= %d", ev.Revision, prevRev)
		}
		prevRev = ev.Revision
	}
	if prevRev != finalRev {
		t.Fatalf("last subscriber revision %d != State().Revision %d", prevRev, finalRev)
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probeStarted := make(chan struct{})
			probeRelease := make(chan struct{})
			nextPoll := make(chan struct{})
			signalNext := sync.OnceFunc(func() { close(nextPoll) })
			blockWatcher := make(chan struct{}, 1)
			dm := &swappableDrive{
				get: func() (model.DriveProps, error) {
					select {
					case <-blockWatcher:
						close(probeStarted)
						<-probeRelease
						if tc.staleErr != nil {
							return model.DriveProps{}, tc.staleErr
						}
						return propsA, nil
					case <-probeRelease:
						signalNext()
					default:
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
			svc := New(Config{OutputDir: t.TempDir(), AutoScan: tc.autoScan, PollInterval: time.Millisecond}, dm, mk, &fakeCatalog{}, fakeVerifier{})
			defer svc.Shutdown()

			if tc.seedFirst {
				// Seed lastSeenKey so the watcher's no-disc branch would fire if not guarded by scanSeq/activeOpID.
				if err := svc.Scan(context.Background(), ""); err != nil {
					t.Fatalf("seed Scan failed: %v", err)
				}
			}

			blockWatcher <- struct{}{}
			stopWatch := startWatcher(t, svc)
			defer stopWatch()
			release := sync.OnceFunc(func() { close(probeRelease) })
			defer release()

			// Wait until watcher's Detect() is in flight, then run and finish a fresh manual Scan.
			await(t, probeStarted)
			if err := svc.Scan(context.Background(), ""); err != nil {
				t.Fatalf("manual Scan failed: %v", err)
			}
			freshID := svc.State().Scan.ScanID

			// A subsequent poll proves the stale result passed through the watcher's commit guard.
			release()
			await(t, nextPoll)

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
	finish := startBlocked(t, bc.release, func() error {
		return svc.Relookup(context.Background(), "Show", 1)
	})
	defer finish()
	await(t, bc.started)

	// Complete a non-ejecting extraction with user-edited naming while Relookup is in flight.
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: scanID,
		Items: []model.ExtractItem{{
			TitleNumber: 0, Kind: "Episode", Media: "Edited Show", Season: "1", Episode: "1", EpisodeTitle: "Saved Title",
		}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	waitForPhase(t, svc, "done")

	// Release the pending Relookup; it must fail instead of overwriting the confirmed extraction state.
	if err := finish(); err == nil {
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
	bmk := &cleanupTrackingMKV{
		started: make(chan struct{}),
		onCancel: func() {
			<-unblock // simulate blocked I/O that ignores context cancellation
		},
	}
	svc := New(Config{OutputDir: t.TempDir()}, dm, bmk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()
	defer close(unblock)
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	await(t, bmk.started)

	svc.BeginShutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- svc.WaitWorkers(ctx) }()
	if err := await(t, result); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected WaitWorkers to return context.DeadlineExceeded, got %v", err)
	}
}

type fakeNotifier chan notify.Event

func (f fakeNotifier) Notify(_ context.Context, ev notify.Event) error {
	f <- ev
	return nil
}

type failingMKV struct {
	info makemkv.InfoResult
	err  error
}

func (f *failingMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return f.info, nil
}
func (f *failingMKV) ExtractMKV(_ context.Context, _ string, _ int, _ string, _ makemkv.ProgressFunc) (string, error) {
	return "", f.err
}

type swapFailDriveManager struct {
	fakeDriveManager
	refreshErr error
}

func (d *swapFailDriveManager) RefreshAfterEvent(_ context.Context, _, _, _ string) (*model.DriveProps, error) {
	return nil, d.refreshErr
}

func TestExtractNotifiesOnSuccess(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-n1", FSLabel: "DUNE_2021", IsBluRay: true, HasMedia: true},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "Dune (2021)",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 9300}},
		},
	}
	notif := make(fakeNotifier, 4)
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: true, Notifier: notif}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Dune (2021)"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	select {
	case ev := <-notif:
		if !ev.Success {
			t.Fatalf("expected Success=true, got %+v", ev)
		}
		if ev.DiscLabel != "Dune (2021)" {
			t.Fatalf("DiscLabel = %q, want Dune (2021)", ev.DiscLabel)
		}
		if !ev.Ejected {
			t.Fatalf("expected Ejected=true, got %+v", ev)
		}
		if len(ev.Completed) != 1 {
			t.Fatalf("expected 1 completed file, got %+v", ev.Completed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for success notification")
	}
	waitForPhase(t, svc, "done")
}

func TestExtractNotifiesOnJobFailure(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-n2", FSLabel: "BROKEN_DISC", IsBluRay: true, HasMedia: true},
	}
	mk := &failingMKV{
		info: makemkv.InfoResult{
			Label:  "Broken Disc",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3000}},
		},
		err: errors.New("read error on sector 42"),
	}
	notif := make(fakeNotifier, 4)
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: true, Notifier: notif}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Broken Movie"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	select {
	case ev := <-notif:
		if ev.Success {
			t.Fatalf("expected Success=false, got %+v", ev)
		}
		if ev.DiscLabel != "Broken Disc" {
			t.Fatalf("DiscLabel = %q, want Broken Disc", ev.DiscLabel)
		}
		if len(ev.Failed) != 1 {
			t.Fatalf("expected 1 failure entry, got %+v", ev.Failed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for failure notification")
	}
}

func TestExtractNotifiesOnFatalDriveSwapError(t *testing.T) {
	dm := &swapFailDriveManager{
		fakeDriveManager: fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-n3", FSLabel: "SWAP_DISC", IsBluRay: true, HasMedia: true},
		},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "Swap Disc",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3000}},
		},
	}
	notif := make(fakeNotifier, 4)
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: false, Notifier: notif}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	dm.refreshErr = errors.New("disc changed during operation")
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Swap Movie"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	select {
	case ev := <-notif:
		if ev.Success {
			t.Fatalf("expected Success=false on fatal drive swap, got %+v", ev)
		}
		if ev.Message == "" {
			t.Fatalf("expected non-empty failure message, got %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fatal error notification")
	}
}

func TestExtractCancelDoesNotNotify(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-n5", FSLabel: "CANCEL_DISC", IsBluRay: true, HasMedia: true},
	}
	bmk := &cleanupTrackingMKV{
		started: make(chan struct{}),
	}
	notif := make(fakeNotifier, 4)
	svc := New(Config{OutputDir: t.TempDir(), Notifier: notif}, dm, bmk, &fakeCatalog{}, fakeVerifier{})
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
	await(t, bmk.started)
	if !svc.Cancel() {
		t.Fatal("expected Cancel to return true")
	}
	waitForPhase(t, svc, "error")
	if len(notif) != 0 {
		t.Fatalf("expected 0 notifications on user cancellation, got %d", len(notif))
	}
}

func TestExtractCancelDuringSuccessfulEjectDoesNotNotify(t *testing.T) {
	dm := &blockingEjectDrive{
		fakeDriveManager: fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-n6", FSLabel: "EJECT_CANCEL", IsBluRay: true, HasMedia: true},
		},
		ejectStarted: make(chan struct{}),
		ejectRelease: make(chan struct{}),
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "Eject Cancel",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 3000}},
		},
	}
	notif := make(fakeNotifier, 4)
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: true, Notifier: notif}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	release := sync.OnceFunc(func() { close(dm.ejectRelease) })
	defer release()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if err := svc.Extract(context.Background(), model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Eject Cancel Movie"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}

	await(t, dm.ejectStarted)
	if !svc.Cancel() {
		t.Fatal("expected Cancel to return true while Eject is in progress")
	}
	release()

	st := waitForPhase(t, svc, "error")
	if !dm.ejected || len(notif) != 0 {
		t.Fatalf("expected successful eject without notification, ejected=%v notifications=%d", dm.ejected, len(notif))
	}
	if !strings.Contains(st.Message, "cancelled") {
		t.Fatalf("expected cancelled error state, got %q", st.Message)
	}
}

func TestEndToEndGotifyIntegration(t *testing.T) {
	const testToken = "A-integration-test-token"
	type receivedMsg struct {
		Method   string
		Path     string
		Query    string
		Key      string
		Title    string
		Message  string
		Priority int
	}

	var (
		mu         sync.Mutex
		statusCode = http.StatusOK
		gotCh      = make(chan receivedMsg, 8)
	)
	gotifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Title    string `json:"title"`
			Message  string `json:"message"`
			Priority int    `json:"priority"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		msg := receivedMsg{
			Method:   r.Method,
			Path:     r.URL.Path,
			Query:    r.URL.RawQuery,
			Key:      r.Header.Get("X-Gotify-Key"),
			Title:    body.Title,
			Message:  body.Message,
			Priority: body.Priority,
		}
		mu.Lock()
		code := statusCode
		mu.Unlock()
		gotCh <- msg
		w.WriteHeader(code)
		if code >= 400 {
			_, _ = w.Write([]byte("server error with " + testToken))
		} else {
			_, _ = w.Write([]byte(`{"id":1}`))
		}
	}))
	defer gotifySrv.Close()

	gc, err := notify.NewGotifyFromConfig(gotifySrv.URL, testToken, 6)
	if err != nil {
		t.Fatalf("NewGotifyFromConfig: %v", err)
	}

	t.Run("success reaches Gotify and updates service subscribers", func(t *testing.T) {
		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "e2e-1", FSLabel: "MATRIX_1999", IsBluRay: true, HasMedia: true},
		}
		mk := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "The Matrix",
				Medium: "Blu-ray disc",
				Titles: []model.Title{{Number: 0, Seconds: 8160}},
			},
		}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: true, Notifier: gc}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()

		sub, unsub := svc.Subscribe()
		defer unsub()

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "The Matrix (1999)"}},
		}); err != nil {
			t.Fatalf("Extract: %v", err)
		}

		var msg receivedMsg
		select {
		case msg = <-gotCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Gotify HTTP POST")
		}
		waitForPhase(t, svc, "done")

		if msg.Method != http.MethodPost || msg.Path != "/message" || msg.Query != "" || msg.Key != testToken || msg.Priority != 6 {
			t.Fatalf("unexpected Gotify request: %+v", msg)
		}
		if !strings.Contains(msg.Title, "The Matrix") || !strings.Contains(msg.Message, "Disc ejected.") {
			t.Fatalf("unexpected Gotify payload: %+v", msg)
		}

		sawDone := false
		sawSentLog := false
		deadline := time.After(2 * time.Second)
	drainLoop:
		for !sawDone || !sawSentLog {
			select {
			case st := <-sub:
				if st.Phase == "done" {
					sawDone = true
				}
				for _, line := range st.Logs {
					if strings.Contains(line, testToken) {
						t.Fatalf("subscriber log leaked token: %s", line)
					}
					if strings.Contains(line, "Sent Gotify notification.") {
						sawSentLog = true
					}
				}
			case <-deadline:
				break drainLoop
			}
		}
		if !sawDone || !sawSentLog {
			t.Fatalf("expected subscriber done=%v and sentLog=%v", sawDone, sawSentLog)
		}
	})

	t.Run("failure sends failure notification", func(t *testing.T) {
		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "e2e-2", FSLabel: "BAD_DISC", IsBluRay: true, HasMedia: true},
		}
		mk := &failingMKV{
			info: makemkv.InfoResult{
				Label:  "Bad Disc",
				Medium: "Blu-ray disc",
				Titles: []model.Title{{Number: 0, Seconds: 3000}},
			},
			err: errors.New("optical read error"),
		}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: false, Notifier: gc}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Bad Movie"}},
		}); err != nil {
			t.Fatalf("Extract: %v", err)
		}

		select {
		case msg := <-gotCh:
			if !strings.Contains(msg.Title, "Bad Disc failed") || !strings.Contains(msg.Message, "failed 1") {
				t.Fatalf("unexpected failure notification: %+v", msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for failure notification")
		}
		waitForPhase(t, svc, "error")
	})

	t.Run("delivery HTTP 500 preserves done phase and logs warning without leaking token", func(t *testing.T) {
		mu.Lock()
		statusCode = http.StatusInternalServerError
		mu.Unlock()
		defer func() {
			mu.Lock()
			statusCode = http.StatusOK
			mu.Unlock()
		}()

		dm := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "e2e-3", FSLabel: "OK_DISC_500", IsBluRay: true, HasMedia: true},
		}
		mk := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "OK Disc 500",
				Medium: "Blu-ray disc",
				Titles: []model.Title{{Number: 0, Seconds: 3000}},
			},
		}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: false, Notifier: gc}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "OK Movie 500"}},
		}); err != nil {
			t.Fatalf("Extract: %v", err)
		}

		select {
		case msg := <-gotCh:
			if !strings.Contains(msg.Message, "Disc not ejected.") {
				t.Fatalf("expected negative eject status, got: %+v", msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for HTTP 500 notification attempt")
		}
		st := waitForPhase(t, svc, "done")
		if len(st.Progress.Completed) != 1 {
			t.Fatalf("expected 1 completed file after Gotify 500, got %+v", st.Progress.Completed)
		}
		if info, err := os.Stat(filepath.Join(st.OutputDir, st.Progress.Completed[0])); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("expected the saved file after Gotify 500, got %v (%v)", info, err)
		}
		sawWarn := false
		for _, line := range st.Logs {
			if strings.Contains(line, testToken) {
				t.Fatalf("logs leaked token: %s", line)
			}
			if strings.Contains(line, "Gotify notification failed: Gotify returned HTTP 500") {
				sawWarn = true
			}
		}
		if !sawWarn {
			t.Fatalf("expected HTTP 500 warning in logs, got %v", st.Logs)
		}
	})
}

type fakeEpisodeFallbackCatalog struct {
	primaryNodes                []catalog.MediaNode
	fallbackNodes               []catalog.MediaNode
	fallbackCalls               int
	primaryQuery, fallbackQuery string
	byID                        bool
	fallbackSeason              int
}

func (f *fakeEpisodeFallbackCatalog) Lookup(_ context.Context, query string, byID bool) ([]catalog.MediaNode, string, error) {
	f.primaryQuery, f.byID = query, byID
	if len(f.primaryNodes) == 0 {
		return nil, "none", nil
	}
	return f.primaryNodes, "live", nil
}

func (f *fakeEpisodeFallbackCatalog) LookupEpisodes(_ context.Context, query string, season int) ([]catalog.MediaNode, string, error) {
	f.fallbackQuery, f.fallbackSeason = query, season
	f.fallbackCalls++
	if len(f.fallbackNodes) == 0 {
		return nil, "none", nil
	}
	return f.fallbackNodes, "tvmaze", nil
}

func (f *fakeEpisodeFallbackCatalog) requireLookup(t *testing.T, calls int, query string, season int) {
	t.Helper()
	if f.byID || f.primaryQuery != query || f.fallbackCalls != calls || f.fallbackQuery != query || f.fallbackSeason != season {
		t.Fatalf("want title lookup %q, %d fallback call(s), last season %d, got primary=%q byID=%v calls=%d fallback=%q season=%d",
			query, calls, season, f.primaryQuery, f.byID, f.fallbackCalls, f.fallbackQuery, f.fallbackSeason)
	}
}

func twoEpisodeDVD(firstSeconds, secondSeconds, firstChapters int) DVDReader {
	return func(string) ([]model.Title, error) {
		return []model.Title{
			{Number: 1, Seconds: firstSeconds, Chapters: firstChapters, Source: "01", Parts: []uint64{1000000, 2000000}, CellSig: "vts01:1-2"},
			{Number: 2, Seconds: secondSeconds, Chapters: 5, Source: "02", Parts: []uint64{3000000, 4000000}, CellSig: "vts01:3-4"},
			{Number: 3, Seconds: firstSeconds + secondSeconds, Chapters: firstChapters + 5, Source: "03", Parts: []uint64{1000000, 2000000, 3000000, 4000000}, CellSig: "vts01:1-4"},
		}, nil
	}
}

func TestServiceTVMazeFallbackAndMovieExclusion(t *testing.T) {
	t.Run("TV DVD falls back to TVMaze when TheDiscDB has no entries", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			fallbackNodes: []catalog.MediaNode{{
				Title: "Obscure Sitcom",
				Year:  2018,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Name: "Episode List",
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Second Act", Season: "1", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Third Charm", Season: "1", Episode: "3"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "10",
				FSUUID:    "tv-fallback-1",
				FSLabel:   "OBSCURE_SITCOM",
				VolumeSet: "S1_D1_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) {
			return []model.Title{
				{Number: 1, Seconds: 1300, Chapters: 5, Source: "01", Parts: []uint64{1000000, 2000000}, CellSig: "vts01:1-2"},
				{Number: 2, Seconds: 1300, Chapters: 5, Source: "02", Parts: []uint64{3000000, 4000000}, CellSig: "vts01:3-4"},
				{Number: 3, Seconds: 2600, Chapters: 4, Source: "03", Parts: []uint64{1000000, 2000000, 3000000, 4000000}, CellSig: "vts01:1-4"},
			}, nil
		})

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if st.Scan == nil || st.Scan.CatalogSource != "tvmaze" || st.Scan.CatalogMedia != "Obscure Sitcom" {
			t.Fatalf("expected tvmaze fallback state, got %+v", st.Scan)
		}
		if len(st.Scan.SeasonEpisodes) != 3 {
			t.Fatalf("expected 3 SeasonEpisodes from TVMaze, got %+v", st.Scan.SeasonEpisodes)
		}
		if st.Scan.Suggestions[0].Episode != "1" || st.Scan.Suggestions[0].EpisodeTitle != "Pilot" || st.Scan.Suggestions[0].Selected {
			t.Fatalf("expected T01 possible unselected Pilot, got %+v", st.Scan.Suggestions[0])
		}
		st.Scan.SeasonEpisodes[0].Title = "mutated"
		if svc.State().Scan.SeasonEpisodes[0].Title != "Pilot" {
			t.Fatal("mutating cloned SeasonEpisodes leaked into Service state")
		}
	})

	t.Run("Single-title movie does not invoke TVMaze fallback", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "11",
				FSUUID:   "movie-1",
				FSLabel:  "INDIE_MOVIE",
				IsBluRay: true,
				HasMedia: true,
			},
		}
		mk := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "INDIE_MOVIE",
				Medium: "Blu-ray disc",
				Titles: []model.Title{{Number: 0, Seconds: 6400, Chapters: 12, Source: "00001.mpls"}},
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if cat.fallbackCalls != 0 {
			t.Fatalf("expected 0 TVMaze fallback calls for movie disc, got %d", cat.fallbackCalls)
		}
	})

	t.Run("Extras do not suppress mistaken-season all-season recovery", func(t *testing.T) {
		// Disc label mistakenly says S2, while catalog has S3 episodes + 2 S3 extras that match.
		cat := &fakeCatalog{
			nodes: []catalog.MediaNode{{
				Title: "House of the Dragon",
				Releases: []catalog.ReleaseNode{{
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Duration: "0:56:24", Item: &catalog.ItemNode{Type: "Episode", Title: "Rhaenyra Triumphant", Season: "3", Episode: "3"}},
							{Duration: "1:01:30", Item: &catalog.ItemNode{Type: "Episode", Title: "Tumbleton", Season: "3", Episode: "4"}},
							{Duration: "0:33:14", Item: &catalog.ItemNode{Type: "Extra", Title: "Inside S3 E3", Season: "0"}},
							{Duration: "0:31:17", Item: &catalog.ItemNode{Type: "Extra", Title: "Inside S3 E4", Season: "0"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "20",
				FSUUID:   "hotd-typo",
				FSLabel:  "HOUSE_OF_THE_DRAGON_S2_D2",
				IsBluRay: true,
				HasMedia: true,
			},
		}
		mk := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "HOUSE_OF_THE_DRAGON_S2_D2",
				Medium: "Blu-ray disc",
				Titles: []model.Title{
					{Number: 1, Seconds: 3384, Chapters: 8, Source: "00901.mpls"},
					{Number: 2, Seconds: 3690, Chapters: 8, Source: "00902.mpls"},
					{Number: 3, Seconds: 1994, Chapters: 2, Source: "01318.mpls"},
					{Number: 4, Seconds: 1877, Chapters: 2, Source: "01319.mpls"},
				},
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if st.Scan == nil || !st.Scan.Suggestions[0].Selected || st.Scan.Suggestions[0].Season != "3" || st.Scan.Suggestions[0].Episode != "3" {
			t.Fatalf("expected S3E03 recovered despite S2 label and matching extras, got %+v", st.Scan.Suggestions)
		}
	})

	t.Run("Play All TV disc without season label falls back to TVMaze when TheDiscDB only has a movie", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Fargo",
				Year:  1996,
				Releases: []catalog.ReleaseNode{{
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Duration: "1:38:00", Item: &catalog.ItemNode{Type: "MainMovie", Title: "Fargo"}},
						},
					}},
				}},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Fargo",
				Year:  2014,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Name: "Episode List",
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "The Crocodile's Dilemma", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "The Rooster Prince", Season: "1", Episode: "2"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "21",
				FSUUID:   "fargo-tv",
				FSLabel:  "FARGO",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) {
			return []model.Title{
				{Number: 1, Seconds: 3200, Chapters: 6, Source: "01", Parts: []uint64{1000000, 2000000}, CellSig: "vts01:1-2"},
				{Number: 2, Seconds: 3100, Chapters: 6, Source: "02", Parts: []uint64{3000000, 4000000}, CellSig: "vts01:3-4"},
				{Number: 3, Seconds: 6300, Chapters: 12, Source: "03", Parts: []uint64{1000000, 2000000, 3000000, 4000000}, CellSig: "vts01:1-4"},
			}, nil
		})
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if cat.fallbackCalls != 1 || len(svc.State().Scan.SeasonEpisodes) != 2 {
			t.Fatalf("expected TVMaze fallback for unknown-season Play All disc, calls=%d eps=%+v", cat.fallbackCalls, svc.State().Scan.SeasonEpisodes)
		}
	})

	t.Run("Season with only 7-second placeholder entries still falls back to TVMaze", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Stub Show",
				Releases: []catalog.ReleaseNode{{
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Duration: "0:00:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Broken Stub", Season: "8", Episode: "1"}},
						},
					}},
				}},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Stub Show",
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Name: "Episode List",
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Real Ep 1", Season: "8", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Real Ep 2", Season: "8", Episode: "2"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "22",
				FSUUID:    "stub-s8",
				FSLabel:   "STUB_SHOW",
				VolumeSet: "S8_D1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(twoEpisodeDVD(1320, 1320, 5))
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if cat.fallbackCalls != 1 || len(svc.State().Scan.SeasonEpisodes) != 2 {
			t.Fatalf("expected TVMaze fallback when season only has 7s placeholders, calls=%d eps=%+v", cat.fallbackCalls, svc.State().Scan.SeasonEpisodes)
		}
	})

	t.Run("Primary all-season recovery runs before TVMaze fallback on mislabeled Play All DVD", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Drama Show",
				Releases: []catalog.ReleaseNode{{
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Duration: "0:56:24", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 1", Season: "3", Episode: "1"}},
							{Duration: "1:01:30", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 2", Season: "3", Episode: "2"}},
							{Duration: "0:33:14", Item: &catalog.ItemNode{Type: "Extra", Title: "S3 Extra 1", Season: "0"}},
							{Duration: "0:31:17", Item: &catalog.ItemNode{Type: "Extra", Title: "S3 Extra 2", Season: "0"}},
						},
					}},
				}},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Drama Show",
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Wrong S2 Ep 1", Season: "2", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Wrong S2 Ep 2", Season: "2", Episode: "2"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "23",
				FSUUID:    "mislabeled-dvd",
				FSLabel:   "DRAMA_SHOW",
				VolumeSet: "S2_D1_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) {
			return []model.Title{
				{Number: 1, Seconds: 3384, Chapters: 6, Source: "01", Parts: []uint64{1000000, 2000000}, CellSig: "vts01:1-2"},
				{Number: 2, Seconds: 3690, Chapters: 6, Source: "02", Parts: []uint64{3000000, 4000000}, CellSig: "vts01:3-4"},
				{Number: 3, Seconds: 7074, Chapters: 12, Source: "03", Parts: []uint64{1000000, 2000000, 3000000, 4000000}, CellSig: "vts01:1-4"},
				{Number: 4, Seconds: 1994, Chapters: 2, Source: "04", Parts: []uint64{5000000}, CellSig: "vts04:1-1"},
				{Number: 5, Seconds: 1877, Chapters: 2, Source: "05", Parts: []uint64{6000000}, CellSig: "vts05:1-1"},
			}, nil
		})
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if cat.fallbackCalls != 0 {
			t.Fatalf("expected 0 TVMaze calls when primary all-season recovery succeeds, got %d", cat.fallbackCalls)
		}
		if st.Scan.Suggestions[0].Season != "3" || st.Scan.Suggestions[0].EpisodeTitle != "S3 Ep 1" || !st.Scan.Suggestions[0].Selected {
			t.Fatalf("expected recovered S3 Ep 1 selected, got %+v", st.Scan.Suggestions[0])
		}
	})
}

type failOnTitleMKV struct {
	info      makemkv.InfoResult
	failTitle int
}

func (f *failOnTitleMKV) Info(_ context.Context, _ string) (makemkv.InfoResult, error) {
	return f.info, nil
}

func (f *failOnTitleMKV) ExtractMKV(_ context.Context, _ string, titleIdx int, staging string, _ makemkv.ProgressFunc) (string, error) {
	if titleIdx == f.failTitle {
		return "", errors.New("optical read error on scratched sector")
	}
	outFile := filepath.Join(staging, fmt.Sprintf("title_t%02d.mkv", titleIdx))
	if err := os.WriteFile(outFile, []byte("mock-mkv-data"), 0o644); err != nil {
		return "", err
	}
	return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
}

func makeSixEpDVDLayout() ([]model.Title, makemkv.InfoResult) {
	var titles []model.Title
	var playAllParts []uint64
	for i := 1; i <= 6; i++ {
		p1 := uint64(i*1000000 + 100000)
		p2 := uint64(i*1000000 + 200000)
		playAllParts = append(playAllParts, p1, p2)
		titles = append(titles, model.Title{
			Number:   i,
			Seconds:  1320,
			Chapters: 5,
			Source:   fmt.Sprintf("%02d", i),
			Parts:    []uint64{p1, p2},
			CellSig:  fmt.Sprintf("vts01:%d-%d", i*2-1, i*2),
		})
	}
	titles = append(titles, model.Title{
		Number:   7,
		Seconds:  7920,
		Chapters: 12,
		Source:   "07",
		Parts:    playAllParts,
		CellSig:  "vts01:1-12",
	})
	mkvTitles := make([]model.Title, 0, 6)
	for i := 1; i <= 6; i++ {
		mkvTitles = append(mkvTitles, model.Title{
			Number:   i,
			Seconds:  1320,
			Chapters: 5,
			Source:   fmt.Sprintf("%02d", i),
		})
	}
	return titles, makemkv.InfoResult{
		Label:  "SIX_EP_SHOW_S1",
		Medium: "DVD",
		Titles: mkvTitles,
	}
}

func sixEpisodeItems(media string, first int, prefix string) []model.ExtractItem {
	items := make([]model.ExtractItem, 6)
	for i := range items {
		ep := strconv.Itoa(first + i)
		items[i] = model.ExtractItem{
			TitleNumber: i + 1, Kind: "Episode", Media: media, Season: "1",
			Episode: ep, EpisodeTitle: prefix + " " + ep,
		}
	}
	return items
}

func existingSixEpShow(t *testing.T, episodes ...int) string {
	t.Helper()
	outDir := t.TempDir()
	s1Dir := filepath.Join(outDir, "Six Ep Show", "Season 01")
	if err := os.MkdirAll(s1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, ep := range episodes {
		name := fmt.Sprintf("Six Ep Show - S01e%02d - Episode %d.mkv", ep, ep)
		if err := os.WriteFile(filepath.Join(s1Dir, name), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return outDir
}

func sixEpGuide() *fakeEpisodeFallbackCatalog {
	// Build an 18-episode TVMaze season guide (3 discs x 6 episodes).
	var epEntries []catalog.EntryNode
	for ep := 1; ep <= 18; ep++ {
		epEntries = append(epEntries, catalog.EntryNode{
			Item: &catalog.ItemNode{
				Type:    "Episode",
				Title:   fmt.Sprintf("Episode %d", ep),
				Season:  "1",
				Episode: strconv.Itoa(ep),
			},
		})
	}
	for ep := 1; ep <= 6; ep++ {
		epEntries = append(epEntries, catalog.EntryNode{
			Item: &catalog.ItemNode{
				Type:    "Episode",
				Title:   fmt.Sprintf("S2 Episode %d", ep),
				Season:  "2",
				Episode: strconv.Itoa(ep),
			},
		})
	}
	return &fakeEpisodeFallbackCatalog{
		fallbackNodes: []catalog.MediaNode{{
			Title: "Six Ep Show",
			Releases: []catalog.ReleaseNode{{
				Title: "TVMaze Episode Guide",
				Discs: []catalog.DiscNode{{Name: "Episode List", Titles: epEntries}},
			}},
		}},
	}
}

func TestRescanAfterPartialFailureDoesNotIncrementEpisodeNumbers(t *testing.T) {
	t.Run("same disc without disc number stays on E1..E6 across repeated errors, rescans, and reinsert", func(t *testing.T) {
		outDir := t.TempDir()
		dvdTitles, mkvInfo := makeSixEpDVDLayout()
		dm := &fakeDriveManager{props: model.DriveProps{
			Device:   "/dev/sr0",
			DiskSeq:  "10",
			FSUUID:   "disc1-uuid-aaa",
			FSLabel:  "SIX_EP_SHOW_S1", // No Disc 1 tag in volume label!
			IsDVD:    true,
			HasMedia: true,
		}}
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 4}
		cat := sixEpGuide()
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		st := svc.State()
		// User maps titles 1..6 to E1..E6 and extracts; title #4 (E4) fails!
		items := sixEpisodeItems("Six Ep Show", 1, "Episode")
		if err := svc.Extract(context.Background(), model.ExtractRequest{ScanID: st.Scan.ScanID, Items: items}); err != nil {
			t.Fatalf("Extract 1 failed: %v", err)
		}
		afterExt1 := waitForReadError(t, svc)
		if len(afterExt1.Progress.Completed) != 5 {
			t.Fatalf("expected 5 completed + 1 failed, got phase=%q completed=%d failed=%d", afterExt1.Phase, len(afterExt1.Progress.Completed), len(afterExt1.Progress.Failed))
		}

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan 1 failed: %v", err)
		}
		rescan1 := svc.State()
		for i := 0; i < 6; i++ {
			sg := rescan1.Scan.Suggestions[i]
			wantEp := strconv.Itoa(i + 1)
			if sg.Episode != wantEp {
				t.Fatalf("Rescan 1 row %d: got Episode %q, want %q (must not increment to E7+)", i, sg.Episode, wantEp)
			}
			wantExists := (i + 1) != 4
			if sg.Exists != wantExists {
				t.Fatalf("Rescan 1 row %d (ep %s): Exists=%v, want %v", i, wantEp, sg.Exists, wantExists)
			}
		}

		if err := svc.Extract(context.Background(), model.ExtractRequest{ScanID: rescan1.Scan.ScanID, Items: items}); err != nil {
			t.Fatalf("Extract 2 failed: %v", err)
		}
		afterExt2 := waitForReadError(t, svc)
		if len(afterExt2.Progress.Skipped) != 5 {
			t.Fatalf("expected 5 skipped + 1 failed on retry, got %+v", afterExt2.Progress)
		}

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan 2 failed: %v", err)
		}
		rescan2 := svc.State()
		for i := 0; i < 6; i++ {
			sg := rescan2.Scan.Suggestions[i]
			wantEp := strconv.Itoa(i + 1)
			if sg.Episode != wantEp {
				t.Fatalf("Rescan 2 row %d: got Episode %q, want %q (must not increment to E13+)", i, sg.Episode, wantEp)
			}
		}

		// Simulate ejecting, wiping, and reinserting the EXACT same Disc 1 (new DiskSeq, same FSUUID).
		dm.props.DiskSeq = "11"
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan after clean/reinsert failed: %v", err)
		}
		rescan3 := svc.State()
		if rescan3.Scan.Suggestions[0].Episode != "1" || rescan3.Scan.Suggestions[5].Episode != "6" {
			t.Fatalf("reinsert same Disc 1 shifted episodes: first=%q last=%q", rescan3.Scan.Suggestions[0].Episode, rescan3.Scan.Suggestions[5].Episode)
		}

		// Relookup to Season 2 must NOT overwrite Season 2 with Season 1's remembered episodes.
		calls := cat.fallbackCalls
		if err := svc.Relookup(context.Background(), "Six Ep Show", 2); err != nil {
			t.Fatalf("Relookup S2 failed: %v", err)
		}
		cat.requireLookup(t, calls+1, "Six Ep Show", 2)
		s2 := svc.State().Scan
		if s2.Season != 2 || len(s2.SeasonEpisodes) != 6 {
			t.Fatalf("expected six Season 2 picker entries, got %+v", s2)
		}
		for i, ep := range s2.SeasonEpisodes {
			sg := s2.Suggestions[i]
			if sg.Season != "2" || sg.FromDiscHistory || ep.Season != "2" || ep.Episode != strconv.Itoa(i+1) {
				t.Fatalf("Relookup S2 row %d: got suggestion %+v and picker entry %+v", i, sg, ep)
			}
		}

		dm.props.DiskSeq, dm.props.FSUUID = "12", "disc2-uuid-bbb"
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Disc 2 scan failed: %v", err)
		}
		d2Scan := svc.State()
		for i := 0; i < 6; i++ {
			wantEp := strconv.Itoa(i + 7)
			if d2Scan.Scan.Suggestions[i].Episode != wantEp {
				t.Fatalf("Disc 2 row %d: got Episode %q, want %q", i, d2Scan.Scan.Suggestions[i].Episode, wantEp)
			}
		}

		d2Items := sixEpisodeItems("Six Ep Show", 7, "Episode")
		if err := svc.Extract(context.Background(), model.ExtractRequest{ScanID: d2Scan.Scan.ScanID, Items: d2Items}); err != nil {
			t.Fatalf("Disc 2 extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Disc 2 rescan failed: %v", err)
		}
		d2Rescan := svc.State()
		for i := 0; i < 6; i++ {
			sg := d2Rescan.Scan.Suggestions[i]
			wantEp := strconv.Itoa(i + 7)
			if sg.Episode != wantEp {
				t.Fatalf("Disc 2 rescan row %d: got Episode %q, want %q (must not jump to E13+)", i, sg.Episode, wantEp)
			}
			wantExists := (i + 7) != 10
			if sg.Exists != wantExists {
				t.Fatalf("Disc 2 rescan row %d (ep %s): Exists=%v, want %v", i, wantEp, sg.Exists, wantExists)
			}
		}

		dm.props.DiskSeq, dm.props.FSUUID = "13", "disc3-uuid-ccc"
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Disc 3 scan failed: %v", err)
		}
		d3Scan := svc.State()
		if d3Scan.Scan.Suggestions[0].Episode != "13" || d3Scan.Scan.Suggestions[5].Episode != "18" {
			t.Fatalf("Disc 3 expected E13..E18, got first=%q last=%q", d3Scan.Scan.Suggestions[0].Episode, d3Scan.Scan.Suggestions[5].Episode)
		}
	})

	t.Run("zero-DB Disc 1 stays on E1..E6 across partial failure and rescan", func(t *testing.T) {
		outDir := t.TempDir()
		dvdTitles, mkvInfo := makeSixEpDVDLayout()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "20",
				FSUUID:    "zerodb-disc1",
				FSLabel:   "OBSCURE_ZERO_DB",
				VolumeSet: "S1_D1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 4}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		st := svc.State()
		if st.Scan.Suggestions[0].Episode != "1" || st.Scan.Suggestions[5].Episode != "6" {
			t.Fatalf("initial zero-DB Disc 1 expected E1..E6, got %q..%q", st.Scan.Suggestions[0].Episode, st.Scan.Suggestions[5].Episode)
		}

		items := sixEpisodeItems("OBSCURE ZERO DB", 1, "Ep")
		if err := svc.Extract(context.Background(), model.ExtractRequest{ScanID: st.Scan.ScanID, Items: items}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		after := waitForReadError(t, svc)
		if len(after.Progress.Completed) != 5 {
			t.Fatalf("expected a partial failure, got %+v", after.Progress)
		}

		// Repeat without the disc number so the label cannot pin the episode sequence.
		for _, volume := range []string{"S1_D1", "S1"} {
			dm.props.VolumeSet = volume
			if err := svc.Scan(context.Background(), ""); err != nil {
				t.Fatalf("Rescan %s: %v", volume, err)
			}
			scan := svc.State().Scan
			for i := range 6 {
				sg := scan.Suggestions[i]
				if !sg.FromDiscHistory || sg.Episode != strconv.Itoa(i+1) || sg.Exists != (i+1 != 4) {
					t.Fatalf("rescan %s row %d: expected E%d from history with only E04 missing, got %+v", volume, i, i+1, sg)
				}
			}
		}
	})

	t.Run("trailing skipped jobs with preexisting files are flushed to history on failure", func(t *testing.T) {
		outDir := existingSixEpShow(t, 1, 2, 3, 5, 6)
		dvdTitles, mkvInfo := makeSixEpDVDLayout()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "30",
				FSUUID:   "trailing-skip-disc1",
				FSLabel:  "SIX_EP_SHOW_S1",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 4}
		cat := sixEpGuide()
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		items := sixEpisodeItems("Six Ep Show", 1, "Episode")
		if err := svc.Extract(context.Background(), model.ExtractRequest{ScanID: svc.State().Scan.ScanID, Items: items}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		after := waitForReadError(t, svc)
		if len(after.Progress.Skipped) != 5 {
			t.Fatalf("expected 5 skipped + 1 failed, got %+v", after.Progress)
		}

		// E04 alone can anchor the rescan, so verify the trailing skips directly.
		history := svc.snapshotDiscHistory(after.Scan)
		if history == nil {
			t.Fatal("missing disc history after partial failure")
		}
		ripped := history.rippedFor("Six Ep Show", "", 1)
		for _, ep := range []int{5, 6} {
			if history.confirmedByTitle[ep].item != items[ep-1] || !ripped[ep] {
				t.Fatalf("missing confirmed skip for E%02d: %+v", ep, history)
			}
		}

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		rescan := svc.State()
		for i := 0; i < 6; i++ {
			wantEp := strconv.Itoa(i + 1)
			if rescan.Scan.Suggestions[i].Episode != wantEp {
				t.Fatalf("trailing-skip rescan row %d: got Episode %q, want %q", i, rescan.Scan.Suggestions[i].Episode, wantEp)
			}
		}
	})

	t.Run("E04-only retry with preexisting E01-03, E05-06, and E07-12 never emits E07-18 on rescan", func(t *testing.T) {
		outDir := existingSixEpShow(t, 1, 2, 3, 5, 6, 7, 8, 9, 10, 11, 12)
		dvdTitles, mkvInfo := makeSixEpDVDLayout()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "31",
				FSUUID:   "e04-only-retry-disc1",
				FSLabel:  "SIX_EP_SHOW_S1",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 4}
		cat := sixEpGuide()
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		// Submit ONLY E04 (e.g. after Apply Sequence unchecked preexisting E01-03 and E05-06).
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{{
				TitleNumber:  4,
				Kind:         "Episode",
				Media:        "Six Ep Show",
				Season:       "1",
				Episode:      "4",
				EpisodeTitle: "Episode 4",
			}},
		}); err != nil {
			t.Fatalf("E04-only Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan after E04-only failure failed: %v", err)
		}
		rescan := svc.State()
		if rescan.Scan.Suggestions[3].Episode != "4" {
			t.Fatalf("expected title #4 anchored at E04, got %+v", rescan.Scan.Suggestions[3])
		}
		for i := 0; i < 6; i++ {
			ep := rescan.Scan.Suggestions[i].Episode
			if ep != "" && ep != strconv.Itoa(i+1) {
				t.Fatalf("rescan row %d erroneously suggested E%s (must not advance to E07-12): %+v", i, ep, rescan.Scan.Suggestions[i])
			}
		}
	})

	t.Run("incomplete E13-18 runtime catalog never overrides confirmed E04 history on unlabeled disc", func(t *testing.T) {
		outDir := existingSixEpShow(t, 1, 2, 3, 5, 6, 7, 8, 9, 10, 11, 12)
		dvdTitles, mkvInfo := makeSixEpDVDLayout()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "32",
				FSUUID:   "incomplete-runtime-e13-18",
				FSLabel:  "SIX_EP_SHOW_S1",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 4}
		var e13to18 []catalog.EntryNode
		for ep := 13; ep <= 18; ep++ {
			e13to18 = append(e13to18, catalog.EntryNode{
				Duration: "0:22:00",
				Item:     &catalog.ItemNode{Type: "Episode", Title: fmt.Sprintf("Episode %d", ep), Season: "1", Episode: strconv.Itoa(ep)},
			})
		}
		cat := &fakeCatalog{
			nodes: []catalog.MediaNode{{
				Title:    "Six Ep Show",
				Releases: []catalog.ReleaseNode{{Discs: []catalog.DiscNode{{Name: "Disc 3", Titles: e13to18}}}},
			}},
		}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{{
				TitleNumber:  4,
				Kind:         "Episode",
				Media:        "Six Ep Show",
				Season:       "1",
				Episode:      "4",
				EpisodeTitle: "Episode 4",
			}},
		}); err != nil {
			t.Fatalf("E04-only Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		rescan := svc.State()
		if rescan.Scan.Suggestions[3].Episode != "4" || !rescan.Scan.Suggestions[3].FromDiscHistory {
			t.Fatalf("expected title #4 anchored at confirmed E04, got %+v", rescan.Scan.Suggestions[3])
		}
		for i := 0; i < 6; i++ {
			sg := rescan.Scan.Suggestions[i]
			if sg.Selected {
				t.Fatalf("rescan row %d must not auto-select E13-18 over confirmed E04 history: %+v", i, sg)
			}
			if sg.Episode != "" && sg.Episode != strconv.Itoa(i+1) {
				t.Fatalf("rescan row %d erroneously suggested E%s over confirmed E04 history: %+v", i, sg.Episode, sg)
			}
		}
	})

	t.Run("history never restores native DVD title numbers across MakeMKV fallback scan mode", func(t *testing.T) {
		outDir := t.TempDir()
		dvdTitles, _ := makeSixEpDVDLayout()
		// MakeMKV fallback uses 0-based indices where physical title 5 becomes MakeMKV index 4.
		mkvFallbackInfo := makemkv.InfoResult{
			Label:  "SIX_EP_SHOW_S1",
			Medium: "DVD",
			Titles: []model.Title{
				{Number: 0, Seconds: 1320, Chapters: 5, Source: "01"},
				{Number: 1, Seconds: 1320, Chapters: 5, Source: "02"},
				{Number: 2, Seconds: 1320, Chapters: 5, Source: "03"},
				{Number: 3, Seconds: 1320, Chapters: 5, Source: "04"},
				{Number: 4, Seconds: 1320, Chapters: 5, Source: "05"},
				{Number: 5, Seconds: 1320, Chapters: 5, Source: "06"},
			},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "40",
				FSUUID:   "mode-switch-disc1",
				FSLabel:  "SIX_EP_SHOW_S1",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		// Title 4 maps to MakeMKV index 3 (source "04") and fails.
		mk := &failOnTitleMKV{info: mkvFallbackInfo, failTitle: 3}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.Shutdown()
		failIFO := false
		svc.SetDVDReader(func(_ string) ([]model.Title, error) {
			if failIFO {
				return nil, errors.New("IFO read error")
			}
			return dvdTitles, nil
		})

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Native DVD scan failed: %v", err)
		}
		items := sixEpisodeItems("Six Ep Show", 1, "Episode")
		if err := svc.Extract(context.Background(), model.ExtractRequest{ScanID: svc.State().Scan.ScanID, Items: items}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		after := waitForReadError(t, svc)
		if !after.Scan.NativeDVD || !strings.Contains(after.Progress.Failed[0], "S01e04") {
			t.Fatalf("expected native DVD E04 failure, got %+v", after.Progress)
		}
		history := svc.snapshotDiscHistory(after.Scan)
		if history == nil || history.confirmedByTitle[4].item != items[3] || history.confirmedByTitle[4].source != "04" {
			t.Fatal("missing native title 4 history")
		}

		failIFO = true
		for _, source := range []string{"05", "04"} {
			if source == "04" {
				// Match both title and source with E04 present. Only the scan mode distinguishes them.
				mk.info.Titles[3].Source, mk.info.Titles[4].Source = "05", "04"
				path := filepath.Join(outDir, "Six Ep Show", "Season 01", "Six Ep Show - S01e04 - Episode 4.mkv")
				if err := os.WriteFile(path, []byte("ok"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := svc.Scan(context.Background(), ""); err != nil {
				t.Fatalf("MakeMKV fallback rescan failed: %v", err)
			}
			scan := svc.State().Scan
			sg := suggestionsByTitle(t, scan, 4)[4]
			if scan.NativeDVD || sg.Title.Source != source || sg.Episode != "" || sg.FromDiscHistory || sg.Exists {
				t.Fatalf("MakeMKV index 4 (source %s) must not inherit native DVD history: %+v", source, sg)
			}
		}
	})

	t.Run("live SeasonEpisodes existence honors full span coverage in both directions", func(t *testing.T) {
		// Direction 1: publishing combined E01-02 marks separate E01 and E02 picker entries Exists=true.
		outDir1 := t.TempDir()
		dm1 := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "50", FSUUID: "span-1", FSLabel: "SPAN_SHOW_S1", IsBluRay: true, HasMedia: true},
		}
		mk1 := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "SPAN_SHOW_S1",
				Medium: "Blu-ray disc",
				Titles: []model.Title{{Number: 0, Seconds: 2600, Chapters: 10, Source: "00001.mpls"}},
			},
		}
		cat1 := &fakeEpisodeFallbackCatalog{
			fallbackNodes: []catalog.MediaNode{{
				Title: "Span Show",
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Name: "Episode List",
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Part 1", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Part 2", Season: "1", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"}},
						},
					}},
				}},
			}},
		}
		svc1 := New(Config{OutputDir: outDir1, AutoEject: false}, dm1, mk1, cat1, fakeVerifier{})
		defer svc1.Shutdown()
		if err := svc1.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc1.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc1.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "Episode", Media: "Span Show", Season: "1", Episode: "1-2", EpisodeTitle: "Double Feature"}},
		}); err != nil {
			t.Fatalf("Extract 1 failed: %v", err)
		}
		st1 := waitForPhase(t, svc1, "done")
		if !st1.Scan.SeasonEpisodes[0].Exists || !st1.Scan.SeasonEpisodes[1].Exists || st1.Scan.SeasonEpisodes[2].Exists {
			t.Fatalf("expected E01 and E02 Exists=true and E03 Exists=false after publishing E01-02, got %+v", st1.Scan.SeasonEpisodes)
		}

		// Direction 2: publishing E01 then E02 marks combined E01-02 Exists=true only once both exist.
		outDir2 := t.TempDir()
		mk2 := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "SPAN_SHOW_S1",
				Medium: "Blu-ray disc",
				Titles: []model.Title{
					{Number: 0, Seconds: 1300, Chapters: 5, Source: "00001.mpls"},
					{Number: 1, Seconds: 1300, Chapters: 5, Source: "00002.mpls"},
				},
			},
		}
		cat2 := &fakeEpisodeFallbackCatalog{
			fallbackNodes: []catalog.MediaNode{{
				Title: "Span Show",
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Name: "Episode List",
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
						},
					}},
				}},
			}},
		}
		svc2 := New(Config{OutputDir: outDir2, AutoEject: false}, dm1, mk2, cat2, fakeVerifier{})
		defer svc2.Shutdown()
		if err := svc2.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 2 failed: %v", err)
		}
		if err := svc2.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc2.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "Episode", Media: "Span Show", Season: "1", Episode: "1", EpisodeTitle: "Part 1"}},
		}); err != nil {
			t.Fatalf("Extract E01 failed: %v", err)
		}
		st2a := waitForPhase(t, svc2, "done")
		if st2a.Scan.SeasonEpisodes[0].Exists {
			t.Fatalf("combined E01-02 must stay Exists=false when only E01 was published: %+v", st2a.Scan.SeasonEpisodes)
		}
		if err := svc2.Extract(context.Background(), model.ExtractRequest{
			ScanID: st2a.Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 1, Kind: "Episode", Media: "Span Show", Season: "1", Episode: "2", EpisodeTitle: "Part 2"}},
		}); err != nil {
			t.Fatalf("Extract E02 failed: %v", err)
		}
		st2b := waitForPhase(t, svc2, "done")
		if !st2b.Scan.SeasonEpisodes[0].Exists {
			t.Fatalf("combined E01-02 must become Exists=true once both E01 and E02 are published: %+v", st2b.Scan.SeasonEpisodes)
		}

		// Direction 3: Season 00 specials combined range (S00E01 then S00E02 -> combined S00E01-02 Exists=true).
		outDir3 := t.TempDir()
		dm3 := &fakeDriveManager{
			props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "51", FSUUID: "span-s00", FSLabel: "SPECIALS_SHOW", IsBluRay: true, HasMedia: true},
		}
		mk3 := &fakeMKV{
			info: makemkv.InfoResult{
				Label:  "SPECIALS_SHOW",
				Medium: "Blu-ray disc",
				Titles: []model.Title{
					{Number: 0, Seconds: 1300, Chapters: 5, Source: "00001.mpls"},
					{Number: 1, Seconds: 1300, Chapters: 5, Source: "00002.mpls"},
				},
			},
		}
		cat3 := &fakeCatalog{
			nodes: []catalog.MediaNode{{
				Title: "Specials Show",
				Releases: []catalog.ReleaseNode{{
					Title: "Specials Blu-ray",
					Discs: []catalog.DiscNode{{
						Name: "Specials Disc",
						Titles: []catalog.EntryNode{
							{Duration: "0:43:00", Item: &catalog.ItemNode{Type: "Episode", Title: "Holiday Two-Parter", Season: "00", Episode: "1-2"}},
						},
					}},
				}},
			}},
		}
		svc3 := New(Config{OutputDir: outDir3, AutoEject: false}, dm3, mk3, cat3, fakeVerifier{})
		defer svc3.Shutdown()
		if err := svc3.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan S00 failed: %v", err)
		}
		if err := svc3.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc3.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "Episode", Media: "Specials Show", Season: "0", Episode: "1", EpisodeTitle: "Holiday Part 1"}},
		}); err != nil {
			t.Fatalf("Extract S00E01 failed: %v", err)
		}
		st3a := waitForPhase(t, svc3, "done")
		if st3a.Scan.SeasonEpisodes[0].Exists {
			t.Fatalf("combined S00E01-02 must stay Exists=false when only S00E01 exists: %+v", st3a.Scan.SeasonEpisodes)
		}
		if err := svc3.Extract(context.Background(), model.ExtractRequest{
			ScanID: st3a.Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 1, Kind: "Episode", Media: "Specials Show", Season: "0", Episode: "2", EpisodeTitle: "Holiday Part 2"}},
		}); err != nil {
			t.Fatalf("Extract S00E02 failed: %v", err)
		}
		st3b := waitForPhase(t, svc3, "done")
		if !st3b.Scan.SeasonEpisodes[0].Exists {
			t.Fatalf("combined S00E01-02 must become Exists=true once both S00E01 and S00E02 are published: %+v", st3b.Scan.SeasonEpisodes)
		}
	})
}

func TestScanReportsOpenTrayAndNotReadyMessages(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cause        error
		detail, want string
	}{
		{"tray open", drive.ErrTrayOpen, " (/dev/sr1)", "Optical drive tray is open (/dev/sr1). Close the tray and try again."},
		{"drive not ready", drive.ErrDriveNotReady, " (/dev/sr1)", "Optical drive is not ready (/dev/sr1). Wait for the disc to spin up and try again."},
		{"disc unreadable", drive.ErrDiscUnreadable, " (/dev/sr1)", "Disc present, but filesystem could not be read (/dev/sr1). Clean or reseat the disc and try again."},
		{"generic no disc", drive.ErrNoDisc, " in any optical drive", "No disc detected: no disc detected in any optical drive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dm := &blockingEjectDrive{detectErr: fmt.Errorf("%w%s", tc.cause, tc.detail)}
			svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
			defer svc.Shutdown()
			if err := svc.Scan(context.Background(), ""); !errors.Is(err, tc.cause) {
				t.Fatalf("expected %v, got %v", tc.cause, err)
			}
			if st := svc.State(); st.Phase != "error" || st.Message != tc.want {
				t.Fatalf("got phase %q, message %q, want error with %q", st.Phase, st.Message, tc.want)
			}
		})
	}
}

func suggestionsByTitle(t *testing.T, scan *model.DiscScan, numbers ...int) map[int]model.Suggestion {
	t.Helper()
	byNum := make(map[int]model.Suggestion)
	for _, sg := range scan.Suggestions {
		byNum[sg.Title.Number] = sg
	}
	for _, n := range numbers {
		if _, ok := byNum[n]; !ok {
			t.Fatalf("missing suggestion for title %d: %+v", n, scan.Suggestions)
		}
	}
	return byNum
}

func officeDVD(label string) ([]model.Title, makemkv.InfoResult) {
	dvdTitles := []model.Title{
		{Number: 4, Seconds: 1327, Chapters: 5, Source: "04", Parts: []uint64{100, 101}, CellSig: "vts01:1-2"},
		{Number: 5, Seconds: 2050, Chapters: 5, Source: "05", Parts: []uint64{200, 201}, CellSig: "vts01:3-4"},
		{Number: 6, Seconds: 1328, Chapters: 5, Source: "06", Parts: []uint64{300, 301}, CellSig: "vts01:5-6"},
		{Number: 7, Seconds: 2174, Chapters: 5, Source: "07", Parts: []uint64{400, 401}, CellSig: "vts01:7-8"},
		{Number: 1, Seconds: 6879, Chapters: 20, Source: "01", Parts: []uint64{100, 101, 200, 201, 300, 301, 400, 401}, CellSig: "vts01:1-8"},
	}
	mkvInfo := makemkv.InfoResult{
		Label:  label,
		Medium: "DVD",
		Titles: []model.Title{
			{Number: 0, Seconds: 1327, Chapters: 5, Source: "04"},
			{Number: 1, Seconds: 2050, Chapters: 5, Source: "05"},
			{Number: 2, Seconds: 1328, Chapters: 5, Source: "06"},
			{Number: 3, Seconds: 2174, Chapters: 5, Source: "07"},
		},
	}
	return dvdTitles, mkvInfo
}

func officeDVDWithExtras(label string) ([]model.Title, makemkv.InfoResult) {
	dvdTitles, info := officeDVD(label)
	return append(dvdTitles,
		model.Title{Number: 11, Seconds: 807, Chapters: 3, Source: "11", Parts: []uint64{500, 501}, CellSig: "vts01:9-10"},
		model.Title{Number: 12, Seconds: 372, Chapters: 2, Source: "12", Parts: []uint64{600, 601}, CellSig: "vts01:11-12"},
	), info
}

func officeDiscFourCatalog() *fakeCatalog {
	return &fakeCatalog{
		nodes: []catalog.MediaNode{{
			Title: "The Office",
			Releases: []catalog.ReleaseNode{{
				Title: "Season 7 Blu-ray",
				Discs: []catalog.DiscNode{{
					Name: "Disc 4",
					Titles: []catalog.EntryNode{
						{SourceFile: "00019.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Garage Sale", Season: "7", Episode: "19"}},
						{SourceFile: "00020.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Training Day", Season: "7", Episode: "20"}},
						{SourceFile: "00021.mpls", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Michael's Last Dundies", Season: "7", Episode: "21"}},
						{SourceFile: "00022.mpls", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "Goodbye, Michael", Season: "7", Episode: "22"}},
					},
				}},
			}},
		}},
	}
}

func officeSplitCatalog() *fakeCatalog {
	return &fakeCatalog{
		nodes: []catalog.MediaNode{{
			Title: "The Office",
			Releases: []catalog.ReleaseNode{{
				Title: "Season 7 Blu-ray",
				Discs: []catalog.DiscNode{
					{
						Name: "Disc 3",
						Titles: []catalog.EntryNode{
							{SourceFile: "00019.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Garage Sale", Season: "7", Episode: "19"}},
						},
					},
					{
						Name: "Disc 4",
						Titles: []catalog.EntryNode{
							{SourceFile: "00020.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Training Day", Season: "7", Episode: "20"}},
							{SourceFile: "00021.mpls", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Michael's Last Dundies", Season: "7", Episode: "21"}},
							{SourceFile: "00022.mpls", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "Goodbye, Michael", Season: "7", Episode: "22"}},
							{SourceFile: "00080.mpls", Duration: "0:13:27", Item: &catalog.ItemNode{Type: "Extra", Title: "Deleted Scenes", Season: "7"}},
							{SourceFile: "00081.mpls", Duration: "0:06:12", Item: &catalog.ItemNode{Type: "Extra", Title: "Bloopers", Season: "7"}},
						},
					},
				},
			}},
		}},
	}
}

func mislabeledEpisodes() ([]model.Title, makemkv.InfoResult) {
	dvdTitles := []model.Title{
		{Number: 1, Seconds: 1327, Chapters: 5, Source: "01", Parts: []uint64{100, 101}, CellSig: "vts01:1-2"},
		{Number: 2, Seconds: 2050, Chapters: 5, Source: "02", Parts: []uint64{200, 201}, CellSig: "vts01:3-4"},
		{Number: 3, Seconds: 1328, Chapters: 5, Source: "03", Parts: []uint64{300, 301}, CellSig: "vts01:5-6"},
		{Number: 4, Seconds: 2174, Chapters: 5, Source: "04", Parts: []uint64{400, 401}, CellSig: "vts01:7-8"},
	}
	mkvInfo := makemkv.InfoResult{
		Label:  "MISLABELED_SHOW",
		Medium: "DVD",
		Titles: []model.Title{
			{Number: 0, Seconds: 1327, Chapters: 5, Source: "01"},
			{Number: 1, Seconds: 2050, Chapters: 5, Source: "02"},
			{Number: 2, Seconds: 1328, Chapters: 5, Source: "03"},
			{Number: 3, Seconds: 2174, Chapters: 5, Source: "04"},
		},
	}
	return dvdTitles, mkvInfo
}

func mislabeledDVD() ([]model.Title, makemkv.InfoResult) {
	titles, info := mislabeledEpisodes()
	return append(titles, model.Title{Number: 5, Seconds: 6879, Chapters: 20, Source: "05", Parts: []uint64{100, 101, 200, 201, 300, 301, 400, 401}, CellSig: "vts01:1-8"}), info
}

func mislabeledBluRayCatalog() *fakeCatalog {
	return &fakeCatalog{
		nodes: []catalog.MediaNode{{
			Title: "Mislabeled Show",
			Releases: []catalog.ReleaseNode{{
				Title: "Complete Series Blu-ray",
				Discs: []catalog.DiscNode{
					{
						Name: "Season 2 Disc 2",
						Titles: []catalog.EntryNode{
							{SourceFile: "00007.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 7", Season: "2", Episode: "7"}},
							{SourceFile: "00008.mpls", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 8", Season: "2", Episode: "8"}},
							{SourceFile: "00009.mpls", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 9", Season: "2", Episode: "9"}},
						},
					},
					{
						Name: "Season 3 Disc 2",
						Titles: []catalog.EntryNode{
							{SourceFile: "00017.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 7", Season: "3", Episode: "7"}},
							{SourceFile: "00018.mpls", Duration: "0:34:10", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 8", Season: "3", Episode: "8"}},
							{SourceFile: "00019.mpls", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 9", Season: "3", Episode: "9"}},
							{SourceFile: "00020.mpls", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 10", Season: "3", Episode: "10"}},
						},
					},
				},
			}},
		}},
	}
}

func TestSubsequenceDoesNotSuppressAllSeasonRecoveryOrCollideWithConfirmedHistory(t *testing.T) {
	t.Run("fuzzy S2 subsequence does not suppress stronger S3 native DVD all-season recovery", func(t *testing.T) {
		// Mislabeled S2 DVD whose 4 titles match S3E07..E10 by exact native DVD (SourceFile, Duration),
		// while S2 happens to have a 3-of-4 runtime subsequence match.
		dvdTitles, _ := mislabeledDVD()
		cat := &fakeCatalog{
			nodes: []catalog.MediaNode{{
				Title: "Mislabeled Show",
				Releases: []catalog.ReleaseNode{{
					Title: "Complete Series DVD",
					Discs: []catalog.DiscNode{
						{
							Name: "Season 2 Disc 2",
							Titles: []catalog.EntryNode{
								{SourceFile: "00007.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 7", Season: "2", Episode: "7"}},
								{SourceFile: "00008.mpls", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 8", Season: "2", Episode: "8"}},
								{SourceFile: "00009.mpls", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 9", Season: "2", Episode: "9"}},
							},
						},
						{
							Name: "Season 3 Disc 2",
							Titles: []catalog.EntryNode{
								{SourceFile: "01", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 7", Season: "3", Episode: "7"}},
								{SourceFile: "02", Duration: "0:34:10", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 8", Season: "3", Episode: "8"}},
								{SourceFile: "03", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 9", Season: "3", Episode: "9"}},
								{SourceFile: "04", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 10", Season: "3", Episode: "10"}},
							},
						},
					},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "71",
				FSUUID:    "mislabeled-subseq-s2-s3",
				FSLabel:   "MISLABELED_SHOW",
				VolumeSet: "S2_D2_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if len(st.Scan.Suggestions) < 4 {
			t.Fatalf("expected >=4 suggestions, got %+v", st.Scan.Suggestions)
		}
		for i, wantEp := range []string{"7", "8", "9", "10"} {
			sg := st.Scan.Suggestions[i]
			if sg.Season != "3" || sg.Episode != wantEp || !sg.Selected || sg.Confidence != "catalog" {
				t.Fatalf("row %d: expected S03E%s catalog selected via all-season recovery, got %+v", i, wantEp, sg)
			}
		}
	})

	t.Run("confirmed disc history on skipped Play All title prevents subsequence collision", func(t *testing.T) {
		dvdTitles, mkvInfo := officeDVD("THE_OFFICE_S7_D4")
		cat := officeDiscFourCatalog()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "72",
				FSUUID:   "office-s7-d4-confirmed-t5",
				FSLabel:  "THE_OFFICE_S7_D4",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		// MakeMKV index 1 corresponds to physical title #5 (source "05"); fail extraction to record confirmed history.
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 1}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{{
				TitleNumber:  5,
				Kind:         "Episode",
				Media:        "The Office",
				Season:       "7",
				Episode:      "21",
				EpisodeTitle: "Michael's Last Dundies",
			}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		byNum := suggestionsByTitle(t, svc.State().Scan, 5, 6)
		if s5 := byNum[5]; s5.Episode != "21" || !s5.FromDiscHistory || s5.Selected {
			t.Fatalf("expected T5 restored from confirmed history as unselected E21, got %+v", s5)
		}
		if s6 := byNum[6]; s6.Selected || s6.Episode == "21" {
			t.Fatalf("T6 must NOT collide with confirmed T5=E21 or auto-select: %+v", s6)
		}
	})

	t.Run("multi-title extraction with inconsistent implied starts never lets all-season recovery bypass confirmed history", func(t *testing.T) {
		dvdTitles, mkvInfo := officeDVDWithExtras("THE_OFFICE_S7_D4")
		cat := officeSplitCatalog()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "73",
				FSUUID:   "office-s7-d4-multi-confirmed",
				FSLabel:  "THE_OFFICE_S7_D4",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		// Extract #4=E20 (succeeds), #5=E21 (fails at MakeMKV index 1), #7=E22 (succeeds).
		// Implied starts conflict (20-0=20 vs 22-3=19), so confirmedStartEp==0 while confirmedTitleEps is populated.
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 1}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{
				{TitleNumber: 4, Kind: "Episode", Media: "The Office", Season: "7", Episode: "20", EpisodeTitle: "Training Day"},
				{TitleNumber: 5, Kind: "Episode", Media: "The Office", Season: "7", Episode: "21", EpisodeTitle: "Michael's Last Dundies"},
				{TitleNumber: 7, Kind: "Episode", Media: "The Office", Season: "7", Episode: "22", EpisodeTitle: "Goodbye, Michael"},
			},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		byNum := suggestionsByTitle(t, svc.State().Scan, 5, 6)
		if s5 := byNum[5]; s5.Episode != "21" || !s5.FromDiscHistory || s5.Selected {
			t.Fatalf("expected T5 restored from confirmed history as unselected E21, got %+v", s5)
		}
		if s6 := byNum[6]; s6.Selected || s6.Episode == "21" {
			t.Fatalf("T6 must NOT be auto-selected or collide with confirmed T5=E21 via all-season recovery: %+v", s6)
		}
	})

	t.Run("unknown-season scan retains confirmed history and prevents subsequence collision", func(t *testing.T) {
		dvdTitles, mkvInfo := officeDVDWithExtras("THE_OFFICE")
		cat := officeSplitCatalog()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "74",
				FSUUID:   "office-unknown-season-confirmed-t5",
				FSLabel:  "THE_OFFICE", // No season in label -> season == 0!
				IsDVD:    true,
				HasMedia: true,
			},
		}
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 1}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{{
				TitleNumber: 5, Kind: "Episode", Media: "The Office", Season: "7", Episode: "21", EpisodeTitle: "Michael's Last Dundies",
			}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		byNum := suggestionsByTitle(t, svc.State().Scan, 5, 6)
		if s5 := byNum[5]; s5.Episode != "21" || !s5.FromDiscHistory || s5.Selected {
			t.Fatalf("expected T5 restored from confirmed history on unknown-season scan, got %+v", s5)
		}
		if s6 := byNum[6]; s6.Selected || s6.Episode == "21" {
			t.Fatalf("unknown-season scan must NOT auto-select T6 as S07E21 when T5 is confirmed as S07E21: %+v", s6)
		}
	})

	t.Run("confirmed title after interleaved gap matches its real slot instead of rejecting E20-E22", func(t *testing.T) {
		outDir := t.TempDir()
		s7Dir := filepath.Join(outDir, "The Office", "Season 07")
		if err := os.MkdirAll(s7Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{
			"The Office - S07e17 - Threat Level Midnight.mkv",
			"The Office - S07e18 - Todd Packer.mkv",
			"The Office - S07e19 - Garage Sale.mkv",
		} {
			if err := os.WriteFile(filepath.Join(s7Dir, f), []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		dvdTitles, mkvInfo := officeDVD("THE_OFFICE_S7_D4")
		cat := officeDiscFourCatalog()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "75",
				FSUUID:   "office-s7-d4-confirmed-t6-after-gap",
				FSLabel:  "THE_OFFICE_S7_D4",
				IsDVD:    true,
				HasMedia: true,
			},
		}
		// Fail MakeMKV index 2 (physical title #6 = E21, after skipped #5).
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 2}
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{{
				TitleNumber: 6, Kind: "Episode", Media: "The Office", Season: "7", Episode: "21", EpisodeTitle: "Michael's Last Dundies",
			}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		byNum := suggestionsByTitle(t, svc.State().Scan, 4, 5, 6, 7)
		if byNum[4].Episode != "20" || byNum[6].Episode != "21" || byNum[7].Episode != "22" {
			t.Fatalf("expected E20/E21/E22 preserved after confirming T6=E21 past skipped T5, got T4=%+v T6=%+v T7=%+v", byNum[4], byNum[6], byNum[7])
		}
		if byNum[5].Episode != "" || byNum[5].Selected {
			t.Fatalf("skipped T5 must stay blank and unselected (must not get fallback E20), got %+v", byNum[5])
		}
	})

	t.Run("mislabeled S2 DVD prefers complete Blu-ray-sourced S3 ordered run over partial S2 subsequence", func(t *testing.T) {
		dvdTitles, _ := mislabeledDVD()
		cat := mislabeledBluRayCatalog()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "76",
				FSUUID:    "mislabeled-bluray-s2-s3",
				FSLabel:   "MISLABELED_SHOW",
				VolumeSet: "S2_D2_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		for i, wantEp := range []string{"7", "8", "9", "10"} {
			sg := st.Scan.Suggestions[i]
			if sg.Season != "3" || sg.Episode != wantEp || !sg.Selected {
				t.Fatalf("row %d: expected complete S03E%s run selected over partial S2 subsequence, got %+v", i, wantEp, sg)
			}
		}
	})

	t.Run("mislabeled S2/Blu-ray S3 retry never overrides confirmed T2=S03E09 history", func(t *testing.T) {
		dvdTitles, mkvInfo := mislabeledDVD()
		cat := mislabeledBluRayCatalog()
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "77",
				FSUUID:    "mislabeled-bluray-s2-s3-confirmed-t2",
				FSLabel:   "MISLABELED_SHOW",
				VolumeSet: "S2_D2_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 1}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{{
				TitleNumber: 2, Kind: "Episode", Media: "Mislabeled Show", Season: "3", Episode: "9", EpisodeTitle: "S3 Ep 9",
			}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		byNum := suggestionsByTitle(t, svc.State().Scan, 1, 2, 3, 4)
		if s2 := byNum[2]; s2.Season != "3" || s2.Episode != "9" || !s2.FromDiscHistory || s2.Selected {
			t.Fatalf("expected T2 restored from confirmed history as unselected S03E09, got %+v", s2)
		}
		for _, num := range []int{1, 3, 4} {
			if sg := byNum[num]; sg.Selected {
				t.Fatalf("conflicting T%d must NOT be auto-selected when T2 is confirmed as S03E09: %+v", num, sg)
			}
		}
	})

	t.Run("weak S2 contiguous run never replaces confirmed T3=S03E09 on mislabeled 5-title disc", func(t *testing.T) {
		dvdTitles, mkvInfo := mislabeledEpisodes()
		dvdTitles = append(dvdTitles,
			model.Title{Number: 5, Seconds: 1326, Chapters: 5, Source: "05", Parts: []uint64{500, 501}, CellSig: "vts01:9-10"},
			model.Title{Number: 6, Seconds: 8205, Chapters: 25, Source: "06", Parts: []uint64{100, 101, 200, 201, 300, 301, 400, 401, 500, 501}, CellSig: "vts01:1-10"},
		)
		mkvInfo.Titles = append(mkvInfo.Titles, model.Title{Number: 4, Seconds: 1326, Chapters: 5, Source: "05"})
		cat := &fakeCatalog{
			nodes: []catalog.MediaNode{{
				Title: "Mislabeled Show",
				Releases: []catalog.ReleaseNode{{
					Title: "Complete Series Blu-ray",
					Discs: []catalog.DiscNode{
						{
							Name: "Season 2 Disc 2",
							Titles: []catalog.EntryNode{
								{SourceFile: "00007.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 7", Season: "2", Episode: "7"}},
								{SourceFile: "00008.mpls", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 8", Season: "2", Episode: "8"}},
								{SourceFile: "00009.mpls", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 9", Season: "2", Episode: "9"}},
								{SourceFile: "00010.mpls", Duration: "0:22:06", Item: &catalog.ItemNode{Type: "Episode", Title: "S2 Ep 10", Season: "2", Episode: "10"}},
							},
						},
						{
							Name: "Season 3 Disc 2",
							Titles: []catalog.EntryNode{
								{SourceFile: "00017.mpls", Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 7", Season: "3", Episode: "7"}},
								{SourceFile: "00018.mpls", Duration: "0:34:10", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 8", Season: "3", Episode: "8"}},
								{SourceFile: "00019.mpls", Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 9", Season: "3", Episode: "9"}},
								{SourceFile: "00020.mpls", Duration: "0:36:14", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 10", Season: "3", Episode: "10"}},
								{SourceFile: "00021.mpls", Duration: "0:22:06", Item: &catalog.ItemNode{Type: "Episode", Title: "S3 Ep 11", Season: "3", Episode: "11"}},
							},
						},
					},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "78",
				FSUUID:    "mislabeled-5title-confirmed-t3",
				FSLabel:   "MISLABELED_SHOW",
				VolumeSet: "S2_D2_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		// MakeMKV index 2 corresponds to physical title #3; fail extraction of T3=S03E09.
		mk := &failOnTitleMKV{info: mkvInfo, failTitle: 2}
		svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc.Extract(context.Background(), model.ExtractRequest{
			ScanID: svc.State().Scan.ScanID,
			Items: []model.ExtractItem{{
				TitleNumber: 3, Kind: "Episode", Media: "Mislabeled Show", Season: "3", Episode: "9", EpisodeTitle: "S3 Ep 9",
			}},
		}); err != nil {
			t.Fatalf("Extract failed: %v", err)
		}
		waitForReadError(t, svc)

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Rescan failed: %v", err)
		}
		byNum := suggestionsByTitle(t, svc.State().Scan, 1, 2, 3, 4, 5)
		if s3 := byNum[3]; s3.Season != "3" || s3.Episode != "9" || !s3.FromDiscHistory || s3.Selected {
			t.Fatalf("expected T3 restored from confirmed history as unselected S03E09, got %+v", s3)
		}
		for _, num := range []int{1, 2, 4, 5} {
			if sg := byNum[num]; sg.Selected {
				t.Fatalf("conflicting T%d must NOT be preselected for S02 when T3 is confirmed as S03E09: %+v", num, sg)
			}
		}
	})
}

func requireUnmatchedEpisodes(t *testing.T, scan *model.DiscScan, count int) {
	t.Helper()
	if len(scan.Suggestions) != count+1 || !scan.Suggestions[count].IsPlayAll || scan.Suggestions[count].EpisodeTitle != "" {
		t.Fatalf("expected %d episodes and Play All: %+v", count, scan.Suggestions)
	}
	for i, sg := range scan.Suggestions[:count] {
		if sg.Title.Number != i+1 || sg.Season != "1" || sg.Episode != strconv.Itoa(i+1) || sg.EpisodeTitle != "" || sg.Selected {
			t.Fatalf("expected untitled, unselected S01E%02d, got %+v", i+1, sg)
		}
	}
}

func TestServiceIncompleteSeasonTVMazeSupplementation(t *testing.T) {
	t.Run("Primary missing E06 with zero episode matches falls back to TVMaze and matches Disc 1", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Gap Sitcom",
				Year:  2005,
				Releases: []catalog.ReleaseNode{{
					Title: "Season 8 Blu-ray",
					Discs: []catalog.DiscNode{
						{
							Name: "Season 8 Disc 1",
							Titles: []catalog.EntryNode{
								{Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
								{Duration: "0:22:09", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
								{Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
								{Duration: "0:22:06", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
								{Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 5", Season: "8", Episode: "5"}},
								{Duration: "0:05:56", Item: &catalog.ItemNode{Type: "DeletedScene", Title: "Del 1", Season: "8"}},
								{Duration: "0:04:01", Item: &catalog.ItemNode{Type: "DeletedScene", Title: "Del 2", Season: "8"}},
							},
						},
						{
							Name: "Season 8 Disc 2",
							Titles: []catalog.EntryNode{
								{Duration: "0:22:09", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 7", Season: "8", Episode: "7"}},
								{Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 8", Season: "8", Episode: "8"}},
							},
						},
					},
				}},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Gap Sitcom",
				Year:  2005,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 5", Season: "8", Episode: "5"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Doomsday", Season: "8", Episode: "6"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 7", Season: "8", Episode: "7"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 8", Season: "8", Episode: "8"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "90",
				FSUUID:    "gap-sitcom-d1",
				FSLabel:   "GAP_SITCOM",
				VolumeSet: "SEASON_EIGHT_DISC_1_R0",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		dvdTitles, _ := makeSixEpDVDLayout()
		dvdTitles = append(dvdTitles,
			model.Title{Number: 15, Seconds: 356, Chapters: 2, Source: "15", Parts: []uint64{9100000}, CellSig: "vts15:1-1"},
			model.Title{Number: 16, Seconds: 241, Chapters: 2, Source: "16", Parts: []uint64{9200000}, CellSig: "vts16:1-1"},
		)
		svc.SetDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if cat.fallbackCalls != 1 {
			t.Fatalf("expected 1 TVMaze fallback call, got %d", cat.fallbackCalls)
		}
		if len(st.Scan.SeasonEpisodes) != 8 || catalog.HasEpisodeGap(st.Scan.SeasonEpisodes) {
			t.Fatalf("expected 8 contiguous SeasonEpisodes, got %+v", st.Scan.SeasonEpisodes)
		}
		if st.Scan.SeasonEpisodes[0].Seconds != 1328 || st.Scan.SeasonEpisodes[5].Title != "Doomsday" || st.Scan.SeasonEpisodes[5].Seconds != 0 {
			t.Fatalf("expected Blu-ray runtime preserved on E01 and TVMaze Doomsday filling E06, got E01=%+v E06=%+v", st.Scan.SeasonEpisodes[0], st.Scan.SeasonEpisodes[5])
		}
		if st.Scan.Suggestions[5].Episode != "6" || st.Scan.Suggestions[5].EpisodeTitle != "Doomsday" || st.Scan.Suggestions[5].Selected {
			t.Fatalf("expected Play All title 6 matched as unselected S08E06 Doomsday, got %+v", st.Scan.Suggestions[5])
		}
	})

	t.Run("Primary matches Disc 1 but season picker has gap -> TVMaze supplements picker without changing CatalogSource", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Partial Picker Show",
				Year:  2012,
				Releases: []catalog.ReleaseNode{{
					Title: "Season 8 Blu-ray",
					Discs: []catalog.DiscNode{{
						Name: "Season 8 Disc 1",
						Titles: []catalog.EntryNode{
							{Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
							{Duration: "0:22:09", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
							{Duration: "0:22:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
						},
					}},
				}},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Partial Picker Show",
				Year:  2012,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "91",
				FSUUID:    "partial-picker-d1",
				FSLabel:   "PARTIAL_PICKER_SHOW",
				VolumeSet: "S8_D1_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(twoEpisodeDVD(1328, 1329, 5))

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if cat.fallbackCalls != 1 {
			t.Fatalf("expected 1 TVMaze supplement call, got %d", cat.fallbackCalls)
		}
		if st.Scan.CatalogSource != "live" {
			t.Fatalf("expected CatalogSource to stay live after picker-only supplement, got %q", st.Scan.CatalogSource)
		}
		if len(st.Scan.SeasonEpisodes) != 4 || catalog.HasEpisodeGap(st.Scan.SeasonEpisodes) {
			t.Fatalf("expected 4 contiguous SeasonEpisodes, got %+v", st.Scan.SeasonEpisodes)
		}
		if !st.Scan.Suggestions[0].Selected || st.Scan.Suggestions[0].Episode != "1" {
			t.Fatalf("expected primary Disc 1 match preserved, got %+v", st.Scan.Suggestions[0])
		}
	})

	t.Run("Disc 5 with E01-E03 already ripped and catalog ending at E03 supplements tail from TVMaze", func(t *testing.T) {
		outDir := t.TempDir()
		s8Dir := filepath.Join(outDir, "Tail Missing Show", "Season 08")
		if err := os.MkdirAll(s8Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{
			"Tail Missing Show - S08e01 - Ep 1.mkv",
			"Tail Missing Show - S08e02 - Ep 2.mkv",
			"Tail Missing Show - S08e03 - Ep 3.mkv",
		} {
			if err := os.WriteFile(filepath.Join(s8Dir, f), []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Tail Missing Show",
				Year:  2013,
				Releases: []catalog.ReleaseNode{{
					Title: "Season 8 Blu-ray",
					Discs: []catalog.DiscNode{{
						Name: "Season 8 Disc 1",
						Titles: []catalog.EntryNode{
							{Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
							{Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
							{Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
						},
					}},
				}},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Tail Missing Show",
				Year:  2013,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Ep 5", Season: "8", Episode: "5"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "92",
				FSUUID:    "tail-missing-d2",
				FSLabel:   "TAIL_MISSING_SHOW",
				VolumeSet: "S8_D2_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: outDir}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) {
			return []model.Title{
				{Number: 1, Seconds: 1328, Chapters: 5, Source: "01", Parts: []uint64{1000000, 2000000}, CellSig: "vts01:1-2"},
				{Number: 2, Seconds: 1328, Chapters: 5, Source: "02", Parts: []uint64{3000000, 4000000}, CellSig: "vts01:3-4"},
				{Number: 3, Seconds: 2656, Chapters: 10, Source: "03", Parts: []uint64{1000000, 2000000, 3000000, 4000000}, CellSig: "vts01:1-4"},
			}, nil
		})
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if cat.fallbackCalls != 1 {
			t.Fatalf("expected 1 TVMaze supplement call for missing tail, got %d", cat.fallbackCalls)
		}
		if len(st.Scan.SeasonEpisodes) != 5 || st.Scan.SeasonEpisodes[3].Episode != "4" || st.Scan.SeasonEpisodes[4].Episode != "5" {
			t.Fatalf("expected tail episodes E04-E05 supplemented into SeasonEpisodes, got %+v", st.Scan.SeasonEpisodes)
		}
	})

	t.Run("Different-year namesake from TVMaze is not injected even when primary also has a 7s namesake stub", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{
				{
					Title: "The Office",
					Year:  2005,
					Releases: []catalog.ReleaseNode{{
						Title: "2020 Complete Series Blu-ray",
						Discs: []catalog.DiscNode{{
							Name: "Season One Disc One",
							Titles: []catalog.EntryNode{
								// Only E01..E02 present for a 3-episode Disc 1 -> zero primary episode matches.
								{Duration: "0:22:08", Item: &catalog.ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "1"}},
								{Duration: "0:22:09", Item: &catalog.ItemNode{Type: "Episode", Title: "Diversity Day", Season: "1", Episode: "2"}},
							},
						}},
					}},
				},
				{
					// UK Office (2001) has only a 7-second S01 stub -> must NOT authorize 2001 TVMaze!
					Title: "The Office",
					Year:  2001,
					Releases: []catalog.ReleaseNode{{
						Title: "UK Stub",
						Discs: []catalog.DiscNode{{
							Titles: []catalog.EntryNode{
								{Duration: "0:00:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Downsize Stub", Season: "1", Episode: "1"}},
							},
						}},
					}},
				},
			},
			fallbackNodes: []catalog.MediaNode{{
				Title: "The Office",
				Year:  2001,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Downsize", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Work Experience", Season: "1", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "The Quiz", Season: "1", Episode: "3"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "93",
				FSUUID:    "office-us-s1-d1",
				FSLabel:   "THE_OFFICE",
				VolumeSet: "S1_D1_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(func(_ string) ([]model.Title, error) {
			return []model.Title{
				{Number: 1, Seconds: 1328, Chapters: 5, Source: "01", Parts: []uint64{1000000, 2000000}, CellSig: "vts01:1-2"},
				{Number: 2, Seconds: 1329, Chapters: 5, Source: "02", Parts: []uint64{3000000, 4000000}, CellSig: "vts01:3-4"},
				{Number: 3, Seconds: 1327, Chapters: 5, Source: "03", Parts: []uint64{5000000, 6000000}, CellSig: "vts01:5-6"},
				{Number: 4, Seconds: 3984, Chapters: 15, Source: "04", Parts: []uint64{1000000, 2000000, 3000000, 4000000, 5000000, 6000000}, CellSig: "vts01:1-6"},
			}, nil
		})
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		cat.requireLookup(t, 1, "THE OFFICE", 1)
		requireUnmatchedEpisodes(t, st.Scan, 3)
		if eps := st.Scan.SeasonEpisodes; len(eps) != 2 || eps[0].Title != "Pilot" || eps[1].Title != "Diversity Day" {
			t.Fatalf("expected the US Office picker, got %+v", eps)
		}
		if st.Scan.CatalogSource != "live" {
			t.Fatalf("expected CatalogSource to remain live when fallback node was filtered out, got %q", st.Scan.CatalogSource)
		}
	})

	t.Run("Fallback does not split primary combined E01-02 episode in suggestions or picker", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Two Part Premiere Show",
				Year:  2016,
				Releases: []catalog.ReleaseNode{
					{
						Title: "Season 1 Blu-ray",
						Discs: []catalog.DiscNode{{
							Name: "Season 1 Disc 1",
							Titles: []catalog.EntryNode{
								{Duration: "0:42:00", Item: &catalog.ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
							},
						}},
					},
					{
						// Sibling release with only later episodes must NOT bypass Stage 2 via all-TVMaze Disc 1 window.
						Title: "Season 1 Disc 2 Sibling",
						Discs: []catalog.DiscNode{{
							Name: "Season 1 Disc 2",
							Titles: []catalog.EntryNode{
								{Duration: "0:22:00", Item: &catalog.ItemNode{Type: "Episode", Title: "Third Episode", Season: "1", Episode: "3"}},
								{Duration: "0:22:00", Item: &catalog.ItemNode{Type: "Episode", Title: "Fourth Episode", Season: "1", Episode: "4"}},
							},
						}},
					},
				},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Two Part Premiere Show",
				Year:  2016,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Premiere Pt 1", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Premiere Pt 2", Season: "1", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Third Episode", Season: "1", Episode: "3"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Fourth Episode", Season: "1", Episode: "4"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "94",
				FSUUID:    "two-part-d1",
				FSLabel:   "TWO_PART_PREMIERE_SHOW",
				VolumeSet: "S1_D1_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(twoEpisodeDVD(2520, 1320, 8))
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		cat.requireLookup(t, 1, "TWO PART PREMIERE SHOW", 1)
		if len(st.Scan.SeasonEpisodes) != 3 || st.Scan.SeasonEpisodes[0].Episode != "1-2" || st.Scan.SeasonEpisodes[1].Episode != "3" || st.Scan.SeasonEpisodes[2].Episode != "4" {
			t.Fatalf("expected picker [1-2, 3, 4], got %+v", st.Scan.SeasonEpisodes)
		}
		if st.Scan.Suggestions[0].Episode != "1-2" || st.Scan.Suggestions[0].EpisodeTitle != "Two-Part Premiere" || st.Scan.Suggestions[0].Selected || st.Scan.Suggestions[0].Confidence == "ambiguous" {
			t.Fatalf("expected title 1 matched as unselected unambiguous S01E01-02 Two-Part Premiere, got %+v", st.Scan.Suggestions[0])
		}
		if st.Scan.Suggestions[1].Episode != "3" || st.Scan.Suggestions[1].EpisodeTitle != "Third Episode" || st.Scan.Suggestions[1].Selected || st.Scan.Suggestions[1].Confidence == "ambiguous" {
			t.Fatalf("expected title 2 matched as unselected unambiguous S01E03 Third Episode, got %+v", st.Scan.Suggestions[1])
		}

		svc.SetDVDReader(twoEpisodeDVD(1320, 1320, 5))
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 2 failed: %v", err)
		}
		st2 := svc.State()
		cat.requireLookup(t, 2, "TWO PART PREMIERE SHOW", 1)
		requireUnmatchedEpisodes(t, st2.Scan, 2)
		if !slices.Equal(st2.Scan.SeasonEpisodes, st.Scan.SeasonEpisodes) {
			t.Fatalf("expected the same combined picker, got %+v", st2.Scan.SeasonEpisodes)
		}
	})

	t.Run("Stub-only primary with unique TV year rejects conflicting-year TVMaze but accepts same-year TVMaze", func(t *testing.T) {
		primaryStub := []catalog.MediaNode{{
			Title: "The Office",
			Year:  2005,
			Releases: []catalog.ReleaseNode{{
				Title: "US Stub Release",
				Discs: []catalog.DiscNode{{
					Titles: []catalog.EntryNode{
						{Duration: "0:00:07", Item: &catalog.ItemNode{Type: "Episode", Title: "Pilot Stub", Season: "1", Episode: "1"}},
					},
				}},
			}},
		}}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "95",
				FSUUID:    "office-2005-stub-only",
				FSLabel:   "THE_OFFICE",
				VolumeSet: "S1_D1_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		dvdReader := twoEpisodeDVD(1328, 1329, 5)

		catUK := &fakeEpisodeFallbackCatalog{
			primaryNodes: primaryStub,
			fallbackNodes: []catalog.MediaNode{{
				Title: "The Office",
				Year:  2001,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Downsize", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Work Experience", Season: "1", Episode: "2"}},
						},
					}},
				}},
			}},
		}
		svcUK := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, catUK, fakeVerifier{})
		defer svcUK.Shutdown()
		svcUK.SetDVDReader(dvdReader)
		if err := svcUK.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan UK failed: %v", err)
		}
		stUK := svcUK.State()
		catUK.requireLookup(t, 1, "THE OFFICE", 1)
		requireUnmatchedEpisodes(t, stUK.Scan, 2)
		if len(stUK.Scan.SeasonEpisodes) != 0 {
			t.Fatalf("expected conflicting UK (2001) guide rejected for 2005 stub-only primary, got %+v", stUK.Scan.SeasonEpisodes)
		}

		catUS := &fakeEpisodeFallbackCatalog{
			primaryNodes: primaryStub,
			fallbackNodes: []catalog.MediaNode{{
				Title: "The Office",
				Year:  2005,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Diversity Day", Season: "1", Episode: "2"}},
						},
					}},
				}},
			}},
		}
		svcUS := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, catUS, fakeVerifier{})
		defer svcUS.Shutdown()
		svcUS.SetDVDReader(dvdReader)
		if err := svcUS.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan US failed: %v", err)
		}
		stUS := svcUS.State()
		catUS.requireLookup(t, 1, "THE OFFICE", 1)
		if len(stUS.Scan.SeasonEpisodes) != 2 || stUS.Scan.Suggestions[0].EpisodeTitle != "Pilot" || stUS.Scan.Suggestions[1].EpisodeTitle != "Diversity Day" {
			t.Fatalf("expected same-year 2005 TVMaze accepted, eps=%+v sugs=%+v", stUS.Scan.SeasonEpisodes, stUS.Scan.Suggestions)
		}
	})

	t.Run("Untimed primary combined E01-02 is preserved in both suggestions and picker", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{{
				Title: "Untimed Combined Show",
				Year:  2019,
				Releases: []catalog.ReleaseNode{{
					Title: "Season 1 Metadata Release",
					Discs: []catalog.DiscNode{{
						Name: "Season 1 Disc 1",
						Titles: []catalog.EntryNode{
							{Duration: "", Item: &catalog.ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
						},
					}},
				}},
			}},
			fallbackNodes: []catalog.MediaNode{{
				Title: "Untimed Combined Show",
				Year:  2019,
				Releases: []catalog.ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []catalog.DiscNode{{
						Titles: []catalog.EntryNode{
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Premiere Pt 1", Season: "1", Episode: "1"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Premiere Pt 2", Season: "1", Episode: "2"}},
							{Item: &catalog.ItemNode{Type: "Episode", Title: "Third Episode", Season: "1", Episode: "3"}},
						},
					}},
				}},
			}},
		}
		dm := &fakeDriveManager{
			props: model.DriveProps{
				Device:    "/dev/sr0",
				DiskSeq:   "96",
				FSUUID:    "untimed-combined-d1",
				FSLabel:   "UNTIMED_COMBINED_SHOW",
				VolumeSet: "S1_D1_R1",
				IsDVD:     true,
				HasMedia:  true,
			},
		}
		svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, cat, fakeVerifier{})
		defer svc.Shutdown()
		svc.SetDVDReader(twoEpisodeDVD(2520, 1320, 8))
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		st := svc.State()
		if len(st.Scan.SeasonEpisodes) != 2 || st.Scan.SeasonEpisodes[0].Episode != "1-2" || st.Scan.SeasonEpisodes[1].Episode != "3" {
			t.Fatalf("expected picker [1-2, 3], got %+v", st.Scan.SeasonEpisodes)
		}
		if st.Scan.Suggestions[0].Episode != "1-2" || st.Scan.Suggestions[0].EpisodeTitle != "Two-Part Premiere" || st.Scan.Suggestions[0].Selected {
			t.Fatalf("expected title 1 unselected S01E01-02 Two-Part Premiere, got %+v", st.Scan.Suggestions[0])
		}
		if st.Scan.Suggestions[1].Episode != "3" || st.Scan.Suggestions[1].EpisodeTitle != "Third Episode" || st.Scan.Suggestions[1].Selected {
			t.Fatalf("expected title 2 unselected S01E03 Third Episode, got %+v", st.Scan.Suggestions[1])
		}
	})
}

type invalidatingDriveManager struct {
	fakeDriveManager
	calls []string
}

func (d *invalidatingDriveManager) InvalidateCache(dev string) {
	d.calls = append(d.calls, "invalidate "+dev)
}

func (d *invalidatingDriveManager) Detect(ctx context.Context, dev string) (model.DriveProps, error) {
	d.calls = append(d.calls, "detect "+dev)
	return d.fakeDriveManager.Detect(ctx, dev)
}

func TestExplicitScanInvalidatesDriveProbeCache(t *testing.T) {
	dm := &invalidatingDriveManager{
		fakeDriveManager: fakeDriveManager{
			props: model.DriveProps{
				Device:   "/dev/sr0",
				DiskSeq:  "12",
				FSUUID:   "u-inv",
				FSLabel:  "TEST_MOVIE",
				IsBluRay: true,
				HasMedia: true,
			},
		},
	}
	mk := &fakeMKV{
		info: makemkv.InfoResult{
			Label:  "Test Movie",
			Medium: "Blu-ray disc",
			Titles: []model.Title{{Number: 0, Seconds: 5400, Source: "00001.mpls"}},
		},
	}
	svc := New(Config{
		OutputDir:    t.TempDir(),
		RequestedDev: "/dev/sr0",
	}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.Shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if !slices.Equal(dm.calls, []string{"invalidate /dev/sr0", "detect /dev/sr0"}) {
		t.Fatalf("expected invalidation before detection on /dev/sr0, got %v", dm.calls)
	}
}

func TestExtractCatalogBonuses(t *testing.T) {
	out := t.TempDir()
	dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", IsBluRay: true, HasMedia: true, FSUUID: "disc1"}}
	mk := &fakeMKV{info: makemkv.InfoResult{Label: "Show S1", Titles: []model.Title{
		{Number: 1, Source: "001.mpls", Size: 1000, Seconds: 1500},
		{Number: 2, Source: "002.mpls", Size: 200, Seconds: 300},
		{Number: 3, Source: "003.mpls", Size: 100, Seconds: 120},
	}}}
	entries := []catalog.EntryNode{
		{SourceFile: "001.mpls", Size: 1000, Duration: "0:25:00", Item: &catalog.ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "1"}},
		{SourceFile: "002.mpls", Size: 200, Duration: "0:05:00", Item: &catalog.ItemNode{Type: "Extra", Title: "Cast: Q&A"}},
		{SourceFile: "003.mpls", Size: 100, Duration: "0:02:00", Item: &catalog.ItemNode{Type: "DeletedScene", Title: "Opening"}},
	}
	cat := &fakeCatalog{nodes: []catalog.MediaNode{{Title: "Show", Releases: []catalog.ReleaseNode{{Discs: []catalog.DiscNode{{Titles: entries}}}}}}}
	svc := New(Config{OutputDir: out}, dm, mk, cat, fakeVerifier{})
	defer svc.Shutdown()
	ctx := t.Context()
	if err := svc.Scan(ctx, ""); err != nil {
		t.Fatal(err)
	}
	scan := svc.State().Scan
	rows := suggestionsByTitle(t, scan, 1, 2, 3)
	if !rows[1].Selected || rows[2].Selected || rows[3].Selected {
		t.Fatalf("unexpected defaults: %+v", rows)
	}
	extra := model.ExtractItem{TitleNumber: 2, Kind: "Extra", Media: "Show", EpisodeTitle: "Cast: Q&A"}
	for _, bad := range []model.ExtractItem{
		{TitleNumber: 1, Kind: "Extra", Media: "Show", EpisodeTitle: "Pilot"},
		{TitleNumber: 2, Kind: "Extra", Media: "Show", EpisodeTitle: "Wrong"},
	} {
		if err := svc.Extract(ctx, model.ExtractRequest{ScanID: scan.ScanID, Items: []model.ExtractItem{bad}}); err == nil {
			t.Fatalf("accepted mismatched bonus: %+v", bad)
		}
	}
	for _, items := range [][]model.ExtractItem{
		{extra},
		{{TitleNumber: 1, Kind: "Episode", Media: "Edited Show", Season: "1", Episode: "1", EpisodeTitle: "Pilot"},
			{TitleNumber: 3, Kind: "DeletedScene", Media: "Show", EpisodeTitle: "Opening"}, extra},
	} {
		if err := svc.Extract(ctx, model.ExtractRequest{ScanID: scan.ScanID, Items: items}); err != nil {
			t.Fatal(err)
		}
		waitForPhase(t, svc, "done")
	}
	rows = suggestionsByTitle(t, svc.State().Scan, 1, 2, 3)
	if rows[1].Media != "Edited Show" || rows[1].CatalogParent != "Show" || rows[2].CatalogParent != "Show" {
		t.Fatalf("confirmed edit lost the catalog association: %+v", rows)
	}
	if err := svc.Scan(ctx, ""); err != nil {
		t.Fatal(err)
	}
	rows = suggestionsByTitle(t, svc.State().Scan, 2, 3)
	if !slices.Equal(mk.indices, []int{2, 1, 3}) || !rows[2].Exists || !rows[3].Exists ||
		rows[2].PlexPath != "Show/Other/Cast - Q&A.mkv" || rows[3].PlexPath != "Show/Deleted Scenes/Opening.mkv" {
		t.Fatalf("published titles %v, rescanned bonuses %+v", mk.indices, rows)
	}
}
