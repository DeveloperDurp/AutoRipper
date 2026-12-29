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

func (s *Service) shutdown() {
	// Some tests deliberately leave a pending cleanup and assert its error separately.
	_ = s.ShutdownContext(context.Background())
}

func (s *Service) setDVDReader(fn func(string) ([]model.Title, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readDVD = fn
}

func TestOutputFallbackReportsMissingHome(t *testing.T) {
	for _, home := range []string{"", "relative"} {
		t.Setenv("HOME", home)
		svc := New(Config{}, nil, nil, nil, nil)
		t.Cleanup(svc.shutdown)
		state := svc.State()
		if state.OutputDir != "Videos" || !strings.Contains(strings.Join(state.Logs, " "), "Warning: no absolute home") {
			t.Errorf("HOME %q: output %q logs %v", home, state.OutputDir, state.Logs)
		}
	}
}

type fakeDriveManager struct {
	props                 model.DriveProps
	ejected               bool
	detectErr, refreshErr error
	detectFn              func() (model.DriveProps, error)
	refreshFn             func(context.Context, string, string, string) (*model.DriveProps, error)
	ejectFn               func()
}

func (f *fakeDriveManager) Detect(context.Context, string) (model.DriveProps, error) {
	if f.detectFn != nil {
		return f.detectFn()
	}
	if f.detectErr != nil {
		return model.DriveProps{}, f.detectErr
	}
	return f.props, nil
}

func (f *fakeDriveManager) CheckBusy(string) error { return nil }

func (f *fakeDriveManager) RefreshAfterEvent(ctx context.Context, dev, seq, uuid string) (*model.DriveProps, error) {
	if f.refreshFn != nil {
		return f.refreshFn(ctx, dev, seq, uuid)
	}
	return nil, f.refreshErr
}

func (f *fakeDriveManager) Eject(context.Context, string) error {
	if f.ejectFn != nil {
		f.ejectFn()
	}
	f.ejected = true
	return nil
}

func blockEject(dm *fakeDriveManager) (started, release chan struct{}) {
	started, release = make(chan struct{}), make(chan struct{})
	dm.ejectFn = func() {
		close(started)
		<-release // Simulate a successful eject even if cancelled in flight.
	}
	return started, release
}

type fakeMKV struct {
	indices   []int
	info      makemkv.InfoResult
	infoFn    func(context.Context) (makemkv.InfoResult, error)
	extractFn func(context.Context, int, string, makemkv.ProgressFunc) (string, error)
}

func (f *fakeMKV) Info(ctx context.Context, _ string) (makemkv.InfoResult, error) {
	if f.infoFn != nil {
		return f.infoFn(ctx)
	}
	return f.info, nil
}

func (f *fakeMKV) ExtractMKV(ctx context.Context, _ string, titleIdx int, staging string, onProgress makemkv.ProgressFunc) (string, error) {
	f.indices = append(f.indices, titleIdx)
	if f.extractFn != nil {
		return f.extractFn(ctx, titleIdx, staging, onProgress)
	}
	if onProgress != nil {
		onProgress(50, 50, "Saving to MKV file")
		onProgress(100, 100, "Saving to MKV file")
	}
	return writeFakeMKV(staging, 0)
}

func writeFakeMKV(staging string, idx int) (string, error) {
	outFile := filepath.Join(staging, fmt.Sprintf("title_t%02d.mkv", idx))
	if err := os.WriteFile(outFile, []byte("mock-mkv-data"), 0o644); err != nil {
		return "", err
	}
	return `MSG:5005,128,1,"1 titles saved","%1 titles saved","1"`, nil
}

func movieMKV(label string, seconds int) *fakeMKV {
	return &fakeMKV{info: makemkv.InfoResult{Label: label, Medium: "Blu-ray disc", Titles: []model.Title{{Number: 0, Seconds: seconds}}}}
}

func cancelableMKV(onCancel func()) (*fakeMKV, <-chan struct{}) {
	mk := movieMKV("MOVIE", 3600)
	started := make(chan struct{})
	mk.extractFn = func(ctx context.Context, _ int, _ string, _ makemkv.ProgressFunc) (string, error) {
		close(started)
		<-ctx.Done()
		if onCancel != nil {
			onCancel()
		}
		return "", ctx.Err()
	}
	return mk, started
}

func failOnTitle(info makemkv.InfoResult, title int) *fakeMKV {
	return &fakeMKV{info: info, extractFn: func(_ context.Context, idx int, staging string, _ makemkv.ProgressFunc) (string, error) {
		if idx == title {
			return "", errors.New("optical read error on scratched sector")
		}
		return writeFakeMKV(staging, idx)
	}}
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
	defer svc.shutdown()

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

	err := svc.Extract(model.ExtractRequest{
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
	defer svc.shutdown()
	svc.setDVDReader(func(string) ([]model.Title, error) {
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
	if err := svc.Extract(model.ExtractRequest{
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
	defer svc.shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	snap := svc.State()
	snap.Scan.Suggestions[0].Exists = true
	if svc.State().Scan.Suggestions[0].Exists {
		t.Fatal("mutating cloned State().Scan leaked into Service internal state")
	}

	stopRead := make(chan struct{})
	readerDone := make(chan error, 1)
	defer func() {
		close(stopRead)
		requireNoError(t, await(t, readerDone))
	}()
	go func() {
		for {
			if _, err := json.Marshal(svc.State()); err != nil {
				readerDone <- err
				return
			}
			select {
			case <-stopRead:
				readerDone <- nil
				return
			default:
			}
		}
	}()

	err := svc.Extract(model.ExtractRequest{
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

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const serviceTimeout = 5 * time.Second

func waitWorkers(t *testing.T, svc *Service, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	requireNoError(t, svc.WaitWorkers(ctx))
}

func waitForPhase(t *testing.T, svc *Service, phase string) model.AppState {
	t.Helper()
	return waitForPhaseWithin(t, svc, phase, serviceTimeout)
}

func waitForPhaseWithin(t *testing.T, svc *Service, phase string, timeout time.Duration) model.AppState {
	t.Helper()
	waitWorkers(t, svc, timeout)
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
	return awaitWithin(t, ch, serviceTimeout)
}

func awaitWithin[T any](t *testing.T, ch <-chan T, timeout time.Duration) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(timeout):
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

func TestEjectBlockedDuringScanAndShutdownCancelsExtract(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u1", FSLabel: "MOVIE", IsBluRay: true, HasMedia: true},
	}
	infoStarted, infoRelease := make(chan struct{}), make(chan struct{})
	mk, extractStarted := cancelableMKV(nil)
	mk.infoFn = func(ctx context.Context) (makemkv.InfoResult, error) {
		close(infoStarted)
		select {
		case <-infoRelease:
			return makemkv.InfoResult{Label: "Movie", Medium: "Blu-ray disc", Titles: []model.Title{{Number: 1, Seconds: 3600}}}, nil
		case <-ctx.Done():
			return makemkv.InfoResult{}, ctx.Err()
		}
	}
	svc := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.shutdown()

	if err := svc.StartScan(""); err != nil {
		t.Fatalf("StartScan failed: %v", err)
	}
	await(t, infoStarted)
	if err := svc.Eject(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot eject while scanning") {
		t.Fatalf("expected Eject to be rejected while scanning, got %v", err)
	}
	close(infoRelease)

	waitForPhase(t, svc, "ready")

	if err := svc.Extract(model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 1, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("Extract start failed: %v", err)
	}
	await(t, extractStarted)
	svc.shutdown()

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
	defer svc.shutdown()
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

	if err := finish(); err == nil || !strings.Contains(err.Error(), "disc state changed during catalog lookup") {
		t.Fatalf("expected Relookup to reject stale result after disc was ejected, got %v", err)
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
	defer svc.shutdown()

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

	if err := svc.Extract(model.ExtractRequest{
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

func TestStaleScanIDFailedRescanAndEjectExclusion(t *testing.T) {
	dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-1", FSLabel: "DISC1", IsBluRay: true, HasMedia: true}}
	ejectStarted, ejectRelease := blockEject(dm)
	mk := movieMKV("DISC1", 3600)
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("initial Scan failed: %v", err)
	}
	origScanID := svc.State().Scan.ScanID

	// 1. Stale or missing ScanID must be rejected.
	if err := svc.Extract(model.ExtractRequest{
		ScanID: origScanID + "-stale",
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Wrong Disc"}},
	}); err == nil || !strings.Contains(err.Error(), "scan is out of date") {
		t.Fatalf("expected stale ScanID to be rejected, got %v", err)
	}

	// 2. Concurrent Eject reserves drive against StartScan and Extract.
	finish := startBlocked(t, ejectRelease, func() error { return svc.Eject(context.Background()) })
	defer finish()
	await(t, ejectStarted)
	if err := svc.StartScan(""); err == nil || !strings.Contains(err.Error(), "an operation is already in progress") {
		t.Fatalf("expected StartScan to be rejected during Eject, got %v", err)
	}
	if err := svc.Extract(model.ExtractRequest{
		ScanID: origScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err == nil || !strings.Contains(err.Error(), "an operation is already in progress") {
		t.Fatalf("expected Extract to be rejected during Eject, got %v", err)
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
	if err := svc.Scan(context.Background(), ""); !errors.Is(err, dm.detectErr) {
		t.Fatalf("expected replacement Scan to fail, got %v", err)
	}
	if svc.State().Scan != nil {
		t.Fatal("expected obsolete Scan to be cleared after failed replacement scan")
	}
	if err := svc.Extract(model.ExtractRequest{
		ScanID: secondScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Obsolete"}},
	}); err == nil || !strings.Contains(err.Error(), "no scanned disc ready for extraction") {
		t.Fatalf("expected Extract to fail after obsolete scan was cleared, got %v", err)
	}
}

func TestProgressUsesTotalAndUpdatesConfirmedNaming(t *testing.T) {
	dm := &fakeDriveManager{
		props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u-prog", FSLabel: "SHOW", IsBluRay: true, HasMedia: true},
	}
	resume := make(chan struct{}, 1)
	mk := &fakeMKV{info: makemkv.InfoResult{
		Label: "SHOW", Medium: "Blu-ray disc", Titles: []model.Title{{Number: 0, Seconds: 3000}, {Number: 1, Seconds: 3100}},
	}}
	mk.extractFn = func(ctx context.Context, _ int, staging string, onProgress makemkv.ProgressFunc) (string, error) {
		onProgress(90, 25, "Saving to MKV file")
		// Hold each job until the subscriber observes the frame, even when the worker is faster.
		select {
		case <-resume:
			return writeFakeMKV(staging, 0)
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.shutdown()
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	ch, unsub := svc.Subscribe()
	defer unsub()

	st := svc.State()
	if err := svc.Extract(model.ExtractRequest{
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
				resume <- struct{}{}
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
	mk := movieMKV("MOVIE", 3600)
	svc1 := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc1.shutdown()
	if err := svc1.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svc1.Scan failed: %v", err)
	}
	id1 := svc1.State().Scan.ScanID

	svc2 := New(Config{OutputDir: t.TempDir()}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc2.shutdown()
	if err := svc2.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svc2.Scan failed: %v", err)
	}
	id2 := svc2.State().Scan.ScanID
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("expected unique ScanIDs across restarts, got id1=%q id2=%q", id1, id2)
	}
	if err := svc2.Extract(model.ExtractRequest{
		ScanID: id1,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Stale"}},
	}); err == nil || !strings.Contains(err.Error(), "scan is out of date") {
		t.Fatalf("expected svc2 to reject ScanID from prior service instance, got %v", err)
	}

	// Shutdown must wait until an active extraction worker finishes its cleanup.
	cleanupDone := false
	var cleanupMu sync.Mutex
	bmk, started := cancelableMKV(func() {
		time.Sleep(40 * time.Millisecond)
		cleanupMu.Lock()
		cleanupDone = true
		cleanupMu.Unlock()
	})
	svc3 := New(Config{OutputDir: t.TempDir()}, dm, bmk, &fakeCatalog{}, fakeVerifier{})
	defer svc3.shutdown()
	if err := svc3.Scan(context.Background(), ""); err != nil {
		t.Fatalf("svc3.Scan failed: %v", err)
	}
	if err := svc3.Extract(model.ExtractRequest{
		ScanID: svc3.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("svc3.Extract failed: %v", err)
	}
	await(t, started)
	svc3.shutdown()
	cleanupMu.Lock()
	done := cleanupDone
	cleanupMu.Unlock()
	if !done {
		t.Fatal("Shutdown returned before extraction worker completed cleanup")
	}
}

func startWatcher(t *testing.T, svc *Service, stopTimeout time.Duration) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.StartWatcher(ctx)
	}()
	return func() {
		cancel()
		awaitWithin(t, done, stopTimeout)
	}
}

func TestWatcherInvalidatesObsoleteScanWhenAutoScanDisabled(t *testing.T) {
	var mu sync.Mutex
	curProps := model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "disc-a", FSLabel: "DISC_A", IsBluRay: true, HasMedia: true}
	dm := &fakeDriveManager{
		detectFn: func() (model.DriveProps, error) {
			mu.Lock()
			defer mu.Unlock()
			return curProps, nil
		},
	}
	mk := movieMKV("DISC_A", 3600)
	svc := New(Config{OutputDir: t.TempDir(), AutoScan: false, PollInterval: 15 * time.Millisecond}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	defer svc.shutdown()

	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("initial Scan failed: %v", err)
	}
	if svc.State().Scan == nil {
		t.Fatal("expected Scan populated")
	}

	stopWatch := startWatcher(t, svc, serviceTimeout)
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
	defer svc.shutdown()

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
		{name: "manual-mode-stale-nodisc", autoScan: false, seedFirst: true, staleErr: fmt.Errorf("drive: %w", drive.ErrNoDisc)},
		{name: "auto-mode-stale-disc", autoScan: true, seedFirst: false, staleErr: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probeStarted := make(chan struct{})
			probeRelease := make(chan struct{})
			nextPoll := make(chan struct{})
			signalNext := sync.OnceFunc(func() { close(nextPoll) })
			blockWatcher := make(chan struct{}, 1)
			dm := &fakeDriveManager{
				detectFn: func() (model.DriveProps, error) {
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
			mk := movieMKV("MOVIE_B", 3600)
			svc := New(Config{OutputDir: t.TempDir(), AutoScan: tc.autoScan, PollInterval: time.Millisecond}, dm, mk, &fakeCatalog{}, fakeVerifier{})
			defer svc.shutdown()

			if tc.seedFirst {
				// Seed lastSeenKey so the watcher's no-disc branch would fire if not guarded by scanSeq/activeOpID.
				if err := svc.Scan(context.Background(), ""); err != nil {
					t.Fatalf("seed Scan failed: %v", err)
				}
			}

			blockWatcher <- struct{}{}
			stopWatch := startWatcher(t, svc, serviceTimeout)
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
	defer svc.shutdown()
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
	if err := svc.Extract(model.ExtractRequest{
		ScanID: scanID,
		Items: []model.ExtractItem{{
			TitleNumber: 0, Kind: "Episode", Media: "Edited Show", Season: "1", Episode: "1", EpisodeTitle: "Saved Title",
		}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	waitForPhase(t, svc, "done")

	// Release the pending Relookup; it must fail instead of overwriting the confirmed extraction state.
	if err := finish(); err == nil || !strings.Contains(err.Error(), "disc state changed during catalog lookup") {
		t.Fatalf("expected Relookup overlapping completed extraction to be rejected, got %v", err)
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
	bmk, started := cancelableMKV(func() { <-unblock })
	svc := New(Config{OutputDir: t.TempDir()}, dm, bmk, &fakeCatalog{}, fakeVerifier{})
	defer svc.shutdown()
	defer close(unblock)
	if err := svc.Scan(context.Background(), ""); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if err := svc.Extract(model.ExtractRequest{
		ScanID: svc.State().Scan.ScanID,
		Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: "Movie"}},
	}); err != nil {
		t.Fatalf("Extract failed: %v", err)
	}
	await(t, started)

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

func notificationService(t *testing.T, n notify.Notifier, autoEject bool, uuid, label string, mk *fakeMKV) (*Service, *fakeDriveManager) {
	t.Helper()
	dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: uuid, FSLabel: label, IsBluRay: true, HasMedia: true}}
	svc := New(Config{OutputDir: t.TempDir(), AutoEject: autoEject, Notifier: n}, dm, mk, &fakeCatalog{}, fakeVerifier{})
	t.Cleanup(svc.shutdown)
	return svc, dm
}

func extractMovie(t *testing.T, svc *Service, media string) {
	t.Helper()
	requireNoError(t, svc.Extract(model.ExtractRequest{ScanID: svc.State().Scan.ScanID, Items: []model.ExtractItem{{TitleNumber: 0, Kind: "MainMovie", Media: media}}}))
}

func TestExtractNotifiesOnSuccess(t *testing.T) {
	notif := make(fakeNotifier, 4)
	svc, _ := notificationService(t, notif, true, "u-n1", "DUNE_2021", movieMKV("Dune (2021)", 9300))
	requireNoError(t, svc.Scan(t.Context(), ""))
	extractMovie(t, svc, "Dune (2021)")
	ev := await(t, notif)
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
	waitForPhase(t, svc, "done")
}

func TestExtractNotifiesOnJobFailure(t *testing.T) {
	notif := make(fakeNotifier, 4)
	mk := movieMKV("Broken Disc", 3000)
	mk.extractFn = func(context.Context, int, string, makemkv.ProgressFunc) (string, error) {
		return "", errors.New("read error on sector 42")
	}
	svc, dm := notificationService(t, notif, true, "u-n2", "BROKEN_DISC", mk)
	requireNoError(t, svc.Scan(t.Context(), ""))
	extractMovie(t, svc, "Broken Movie")
	ev := await(t, notif)
	waitForPhase(t, svc, "error")
	if ev.Success || ev.Ejected || dm.ejected || ev.DiscLabel != "Broken Disc" ||
		len(ev.Failed) != 1 || !strings.Contains(ev.Failed[0], "read error on sector 42") {
		t.Fatalf("expected job failure without eject, got %+v, ejected=%v", ev, dm.ejected)
	}
}

func TestExtractNotifiesOnFatalDriveSwapError(t *testing.T) {
	notif := make(fakeNotifier, 4)
	svc, dm := notificationService(t, notif, false, "u-n3", "SWAP_DISC", movieMKV("Swap Disc", 3000))
	requireNoError(t, svc.Scan(t.Context(), ""))
	dm.refreshErr = errors.New("disc changed during operation")
	extractMovie(t, svc, "Swap Movie")
	ev := await(t, notif)
	waitForPhase(t, svc, "error")
	if ev.Success || ev.Ejected || dm.ejected || !strings.Contains(ev.Message, dm.refreshErr.Error()) {
		t.Fatalf("expected drive swap failure without eject, got %+v, ejected=%v", ev, dm.ejected)
	}
}

func TestExtractCancelDoesNotNotify(t *testing.T) {
	notif := make(fakeNotifier, 4)
	mk, started := cancelableMKV(nil)
	svc, _ := notificationService(t, notif, false, "u-n5", "CANCEL_DISC", mk)
	requireNoError(t, svc.Scan(t.Context(), ""))
	extractMovie(t, svc, "Cancel Movie")
	await(t, started)
	if !svc.Cancel() {
		t.Fatal("expected Cancel to return true")
	}
	waitForPhase(t, svc, "error")
	if len(notif) != 0 {
		t.Fatalf("expected 0 notifications on user cancellation, got %d", len(notif))
	}
}

func TestExtractCancelDuringSuccessfulEjectDoesNotNotify(t *testing.T) {
	notif := make(fakeNotifier, 4)
	svc, dm := notificationService(t, notif, true, "u-n6", "EJECT_CANCEL", movieMKV("Eject Cancel", 3000))
	ejectStarted, ejectRelease := blockEject(dm)
	release := sync.OnceFunc(func() { close(ejectRelease) })
	defer release()
	requireNoError(t, svc.Scan(t.Context(), ""))
	extractMovie(t, svc, "Eject Cancel Movie")
	await(t, ejectStarted)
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
		Method    string
		Path      string
		Query     string
		Key       string
		Title     string
		Message   string
		Priority  int
		DecodeErr error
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
		decodeErr := json.NewDecoder(r.Body).Decode(&body)
		msg := receivedMsg{
			DecodeErr: decodeErr,
			Method:    r.Method,
			Path:      r.URL.Path,
			Query:     r.URL.RawQuery,
			Key:       r.Header.Get("X-Gotify-Key"),
			Title:     body.Title,
			Message:   body.Message,
			Priority:  body.Priority,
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
		svc, _ := notificationService(t, gc, true, "e2e-1", "MATRIX_1999", movieMKV("The Matrix", 8160))
		sub, unsub := svc.Subscribe()
		defer unsub()
		requireNoError(t, svc.Scan(t.Context(), ""))
		extractMovie(t, svc, "The Matrix (1999)")
		msg := await(t, gotCh)
		requireNoError(t, msg.DecodeErr)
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
		mk := movieMKV("Bad Disc", 3000)
		mk.extractFn = func(context.Context, int, string, makemkv.ProgressFunc) (string, error) {
			return "", errors.New("optical read error")
		}
		svc, _ := notificationService(t, gc, false, "e2e-2", "BAD_DISC", mk)
		requireNoError(t, svc.Scan(t.Context(), ""))
		extractMovie(t, svc, "Bad Movie")
		msg := await(t, gotCh)
		requireNoError(t, msg.DecodeErr)
		if !strings.Contains(msg.Title, "Bad Disc failed") || !strings.Contains(msg.Message, "failed 1") {
			t.Fatalf("unexpected failure notification: %+v", msg)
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

		svc, _ := notificationService(t, gc, false, "e2e-3", "OK_DISC_500", movieMKV("OK Disc 500", 3000))
		requireNoError(t, svc.Scan(t.Context(), ""))
		extractMovie(t, svc, "OK Movie 500")
		msg := await(t, gotCh)
		requireNoError(t, msg.DecodeErr)
		if !strings.Contains(msg.Message, "Disc not ejected.") {
			t.Fatalf("expected negative eject status, got: %+v", msg)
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

func (f *fakeEpisodeFallbackCatalog) LookupEpisodes(_ context.Context, query string, season, year int) ([]catalog.MediaNode, string, error) {
	f.fallbackQuery, f.fallbackSeason = query, season
	f.fallbackCalls++
	if len(f.fallbackNodes) == 0 {
		return nil, "none", nil
	}
	var compatible []catalog.MediaNode
	for _, n := range f.fallbackNodes {
		if year == 0 || n.Year == 0 || n.Year == year {
			compatible = append(compatible, n)
		}
	}
	return compatible, "tvmaze", nil
}

func (f *fakeEpisodeFallbackCatalog) requireLookup(t *testing.T, calls int, query string, season int) {
	t.Helper()
	if f.byID || f.primaryQuery != query || f.fallbackCalls != calls || f.fallbackQuery != query || f.fallbackSeason != season {
		t.Fatalf("want title lookup %q, %d fallback call(s), last season %d, got primary=%q byID=%v calls=%d fallback=%q season=%d",
			query, calls, season, f.primaryQuery, f.byID, f.fallbackCalls, f.fallbackQuery, f.fallbackSeason)
	}
}

func epEntry(season, episode, title, duration, source string) catalog.EntryNode {
	return catalog.EntryNode{SourceFile: source, Duration: duration, Item: &catalog.ItemNode{Type: "Episode", Season: season, Episode: episode, Title: title}}
}

func episodeDisc(name string, entries ...catalog.EntryNode) catalog.DiscNode {
	return catalog.DiscNode{Name: name, Titles: entries}
}

func discRelease(title string, discs ...catalog.DiscNode) catalog.ReleaseNode {
	return catalog.ReleaseNode{Title: title, Discs: discs}
}

func discMedia(title string, year int, releases ...catalog.ReleaseNode) catalog.MediaNode {
	return catalog.MediaNode{Title: title, Year: year, Releases: releases}
}

func tvmazeMedia(title string, year int, disc, season string, titles ...string) catalog.MediaNode {
	entries := make([]catalog.EntryNode, len(titles))
	for i, name := range titles {
		entries[i] = epEntry(season, strconv.Itoa(i+1), name, "", "")
	}
	return discMedia(title, year, discRelease("TVMaze Episode Guide", episodeDisc(disc, entries...)))
}

type dvdEpisode struct{ seconds, chapters int }

func playAllDVD(episodes []dvdEpisode, allChapters int, extras ...model.Title) func(string) ([]model.Title, error) {
	return func(string) ([]model.Title, error) {
		titles := make([]model.Title, 0, len(episodes)+1+len(extras))
		allNum := len(episodes) + 1
		all := model.Title{
			Number: allNum, Chapters: allChapters, Source: fmt.Sprintf("%02d", allNum),
			CellSig: fmt.Sprintf("vts01:1-%d", len(episodes)*2),
		}
		for i, ep := range episodes {
			first := 2*i + 1
			parts := []uint64{uint64(first) * 1000000, uint64(first+1) * 1000000}
			titles = append(titles, model.Title{
				Number: i + 1, Seconds: ep.seconds, Chapters: ep.chapters, Source: fmt.Sprintf("%02d", i+1),
				Parts: parts, CellSig: fmt.Sprintf("vts01:%d-%d", first, first+1),
			})
			all.Seconds += ep.seconds
			all.Parts = append(all.Parts, parts...)
		}
		titles = append(titles, all)
		return append(titles, extras...), nil
	}
}

func TestServiceTVMazeFallbackAndMovieExclusion(t *testing.T) {
	t.Run("TV DVD falls back to TVMaze when TheDiscDB has no entries", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Obscure Sitcom", 2018, "Episode List", "1", "Pilot", "Second Act", "Third Charm")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{1300, 5}, {1300, 5}}, 4))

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
		defer svc.shutdown()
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
			nodes: []catalog.MediaNode{discMedia("House of the Dragon", 0, discRelease("", episodeDisc("",
				epEntry("3", "3", "Rhaenyra Triumphant", "0:56:24", ""),
				epEntry("3", "4", "Tumbleton", "1:01:30", ""),
				catalog.EntryNode{Duration: "0:33:14", Item: &catalog.ItemNode{Season: "0", Title: "Inside S3 E3", Type: "Extra"}},
				catalog.EntryNode{Duration: "0:31:17", Item: &catalog.ItemNode{Season: "0", Title: "Inside S3 E4", Type: "Extra"}},
			)))},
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
		defer svc.shutdown()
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
			primaryNodes: []catalog.MediaNode{discMedia("Fargo", 1996, discRelease("", episodeDisc("",
				catalog.EntryNode{Duration: "1:38:00", Item: &catalog.ItemNode{Title: "Fargo", Type: "MainMovie"}},
			)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Fargo", 2014, "Episode List", "1", "The Crocodile's Dilemma", "The Rooster Prince")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{3200, 6}, {3100, 6}}, 12))
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if cat.fallbackCalls != 1 || len(svc.State().Scan.SeasonEpisodes) != 2 {
			t.Fatalf("expected TVMaze fallback for unknown-season Play All disc, calls=%d eps=%+v", cat.fallbackCalls, svc.State().Scan.SeasonEpisodes)
		}
	})

	t.Run("Season with only 7-second placeholder entries still falls back to TVMaze", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{discMedia("Stub Show", 0, discRelease("", episodeDisc("",
				epEntry("8", "1", "Broken Stub", "0:00:07", ""),
			)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Stub Show", 0, "Episode List", "8", "Real Ep 1", "Real Ep 2")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{1320, 5}, {1320, 5}}, 10))
		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if cat.fallbackCalls != 1 || len(svc.State().Scan.SeasonEpisodes) != 2 {
			t.Fatalf("expected TVMaze fallback when season only has 7s placeholders, calls=%d eps=%+v", cat.fallbackCalls, svc.State().Scan.SeasonEpisodes)
		}
	})

	t.Run("Primary all-season recovery runs before TVMaze fallback on mislabeled Play All DVD", func(t *testing.T) {
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{discMedia("Drama Show", 0, discRelease("", episodeDisc("",
				epEntry("3", "1", "S3 Ep 1", "0:56:24", ""),
				epEntry("3", "2", "S3 Ep 2", "1:01:30", ""),
				catalog.EntryNode{Duration: "0:33:14", Item: &catalog.ItemNode{Season: "0", Title: "S3 Extra 1", Type: "Extra"}},
				catalog.EntryNode{Duration: "0:31:17", Item: &catalog.ItemNode{Season: "0", Title: "S3 Extra 2", Type: "Extra"}},
			)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Drama Show", 0, "", "2", "Wrong S2 Ep 1", "Wrong S2 Ep 2")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{3384, 6}, {3690, 6}}, 12,
			model.Title{Number: 4, Seconds: 1994, Chapters: 2, Source: "04", Parts: []uint64{5000000}, CellSig: "vts04:1-1"},
			model.Title{Number: 5, Seconds: 1877, Chapters: 2, Source: "05", Parts: []uint64{6000000}, CellSig: "vts05:1-1"},
		))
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

func seedSeasonFiles(t *testing.T, show, seasonDir string, filenames ...string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, show, seasonDir)
	requireNoError(t, os.MkdirAll(dir, 0o755))
	for _, name := range filenames {
		requireNoError(t, os.WriteFile(filepath.Join(dir, name), []byte("ok"), 0o644))
	}
	return root
}

func existingSixEpShow(t *testing.T, episodes ...int) string {
	t.Helper()
	names := make([]string, len(episodes))
	for i, ep := range episodes {
		names[i] = fmt.Sprintf("Six Ep Show - S01e%02d - Episode %d.mkv", ep, ep)
	}
	return seedSeasonFiles(t, "Six Ep Show", "Season 01", names...)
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

type dvdFailure struct {
	outDir, seq, uuid, volumeSet string
	titles                       []model.Title
	info                         makemkv.InfoResult
	catalog                      catalog.Client
	failIndex                    int
}

func scanAndFailExtract(t *testing.T, disc dvdFailure, items ...model.ExtractItem) (*Service, model.AppState) {
	t.Helper()
	dm := &fakeDriveManager{props: model.DriveProps{
		Device: "/dev/sr0", DiskSeq: disc.seq, FSUUID: disc.uuid, FSLabel: disc.info.Label,
		VolumeSet: disc.volumeSet, IsDVD: true, HasMedia: true,
	}}
	svc := New(Config{OutputDir: disc.outDir}, dm, failOnTitle(disc.info, disc.failIndex), disc.catalog, fakeVerifier{})
	t.Cleanup(svc.shutdown)
	svc.setDVDReader(func(string) ([]model.Title, error) { return disc.titles, nil })
	requireNoError(t, svc.Scan(t.Context(), ""))
	requireNoError(t, svc.Extract(model.ExtractRequest{ScanID: svc.State().Scan.ScanID, Items: items}))
	return svc, waitForReadError(t, svc)
}

func scanFailAndRescan(t *testing.T, disc dvdFailure, items ...model.ExtractItem) model.AppState {
	t.Helper()
	svc, _ := scanAndFailExtract(t, disc, items...)
	requireNoError(t, svc.Scan(t.Context(), ""))
	return svc.State()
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
		mk := failOnTitle(mkvInfo, 4)
		cat := sixEpGuide()
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, cat, fakeVerifier{})
		defer svc.shutdown()
		svc.setDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		st := svc.State()
		// User maps titles 1..6 to E1..E6 and extracts; title #4 (E4) fails!
		items := sixEpisodeItems("Six Ep Show", 1, "Episode")
		if err := svc.Extract(model.ExtractRequest{ScanID: st.Scan.ScanID, Items: items}); err != nil {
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

		if err := svc.Extract(model.ExtractRequest{ScanID: rescan1.Scan.ScanID, Items: items}); err != nil {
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
		if err := svc.Extract(model.ExtractRequest{ScanID: d2Scan.Scan.ScanID, Items: d2Items}); err != nil {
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
		mk := failOnTitle(mkvInfo, 4)
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.shutdown()
		svc.setDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		st := svc.State()
		if st.Scan.Suggestions[0].Episode != "1" || st.Scan.Suggestions[5].Episode != "6" {
			t.Fatalf("initial zero-DB Disc 1 expected E1..E6, got %q..%q", st.Scan.Suggestions[0].Episode, st.Scan.Suggestions[5].Episode)
		}

		items := sixEpisodeItems("OBSCURE ZERO DB", 1, "Ep")
		if err := svc.Extract(model.ExtractRequest{ScanID: st.Scan.ScanID, Items: items}); err != nil {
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
		items := sixEpisodeItems("Six Ep Show", 1, "Episode")
		svc, after := scanAndFailExtract(t, dvdFailure{
			outDir: outDir, seq: "30", uuid: "trailing-skip-disc1",
			titles: dvdTitles, info: mkvInfo, catalog: sixEpGuide(), failIndex: 4,
		}, items...)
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
		// Submit ONLY E04 (e.g. after Apply Sequence unchecked preexisting E01-03 and E05-06).
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: outDir, seq: "31", uuid: "e04-only-retry-disc1",
			titles: dvdTitles, info: mkvInfo, catalog: sixEpGuide(), failIndex: 4,
		},
			model.ExtractItem{TitleNumber: 4, Kind: "Episode", Media: "Six Ep Show", Season: "1", Episode: "4", EpisodeTitle: "Episode 4"},
		)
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
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: outDir, seq: "32", uuid: "incomplete-runtime-e13-18",
			titles: dvdTitles, info: mkvInfo, catalog: cat, failIndex: 4,
		},
			model.ExtractItem{TitleNumber: 4, Kind: "Episode", Media: "Six Ep Show", Season: "1", Episode: "4", EpisodeTitle: "Episode 4"},
		)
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
		mk := failOnTitle(mkvFallbackInfo, 3)
		svc := New(Config{OutputDir: outDir, AutoEject: false}, dm, mk, &fakeCatalog{}, fakeVerifier{})
		defer svc.shutdown()
		failIFO := false
		svc.setDVDReader(func(_ string) ([]model.Title, error) {
			if failIFO {
				return nil, errors.New("IFO read error")
			}
			return dvdTitles, nil
		})

		if err := svc.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Native DVD scan failed: %v", err)
		}
		items := sixEpisodeItems("Six Ep Show", 1, "Episode")
		if err := svc.Extract(model.ExtractRequest{ScanID: svc.State().Scan.ScanID, Items: items}); err != nil {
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
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Span Show", 0, "Episode List", "1", "Part 1", "Part 2", "Ep 3")},
		}
		svc1 := New(Config{OutputDir: outDir1, AutoEject: false}, dm1, mk1, cat1, fakeVerifier{})
		defer svc1.shutdown()
		if err := svc1.Scan(context.Background(), ""); err != nil {
			t.Fatalf("Scan 1 failed: %v", err)
		}
		if err := svc1.Extract(model.ExtractRequest{
			ScanID: svc1.State().Scan.ScanID,
			Items:  []model.ExtractItem{{TitleNumber: 0, Kind: "Episode", Media: "Span Show", Season: "1", Episode: "1-2", EpisodeTitle: "Double Feature"}},
		}); err != nil {
			t.Fatalf("Extract 1 failed: %v", err)
		}
		st1 := waitForPhase(t, svc1, "done")
		if !st1.Scan.SeasonEpisodes[0].Exists || !st1.Scan.SeasonEpisodes[1].Exists || st1.Scan.SeasonEpisodes[2].Exists {
			t.Fatalf("expected E01 and E02 Exists=true and E03 Exists=false after publishing E01-02, got %+v", st1.Scan.SeasonEpisodes)
		}

		// Publishing just one part must not mark a combined episode as present.
		for _, tc := range []struct {
			media, season, part string
			props               model.DriveProps
			cat                 catalog.Client
		}{
			{"Span Show", "1", "Part", dm1.props,
				&fakeEpisodeFallbackCatalog{fallbackNodes: []catalog.MediaNode{
					discMedia("Span Show", 0, discRelease("TVMaze Episode Guide", episodeDisc("Episode List",
						epEntry("1", "1-2", "Two-Part Premiere", "", ""),
					))),
				}}},
			// Catalog season "00" must match a confirmed season "0".
			{"Specials Show", "0", "Holiday Part",
				model.DriveProps{Device: "/dev/sr0", DiskSeq: "51", FSUUID: "span-s00", FSLabel: "SPECIALS_SHOW", IsBluRay: true, HasMedia: true},
				&fakeCatalog{nodes: []catalog.MediaNode{
					discMedia("Specials Show", 0, discRelease("Specials Blu-ray", episodeDisc("Specials Disc",
						epEntry("00", "1-2", "Holiday Two-Parter", "0:43:00", ""),
					))),
				}}},
		} {
			t.Run(tc.media, func(t *testing.T) {
				mk := &fakeMKV{info: makemkv.InfoResult{Label: tc.props.FSLabel, Medium: "Blu-ray disc", Titles: []model.Title{
					{Number: 0, Seconds: 1300, Chapters: 5, Source: "00001.mpls"},
					{Number: 1, Seconds: 1300, Chapters: 5, Source: "00002.mpls"},
				}}}
				svc := New(Config{OutputDir: t.TempDir()}, &fakeDriveManager{props: tc.props}, mk, tc.cat, fakeVerifier{})
				defer svc.shutdown()
				requireNoError(t, svc.Scan(t.Context(), ""))
				for i := range 2 {
					ep := strconv.Itoa(i + 1)
					extractConfirmedEpisode(t, svc, svc.State().Scan.ScanID, model.ExtractItem{
						TitleNumber: i, Kind: "Episode", Media: tc.media, Season: tc.season,
						Episode: ep, EpisodeTitle: tc.part + " " + ep,
					})
					eps := svc.State().Scan.SeasonEpisodes
					if len(eps) == 0 || eps[0].Episode != "1-2" || eps[0].Exists != (i == 1) {
						t.Fatalf("after E%s, expected combined E01-02 Exists=%v, got %+v", ep, i == 1, eps)
					}
				}
			})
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
			dm := &fakeDriveManager{detectErr: fmt.Errorf("%w%s", tc.cause, tc.detail)}
			svc := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, &fakeCatalog{}, fakeVerifier{})
			defer svc.shutdown()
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

func mislabeledCatalog(release string, extended bool) *fakeCatalog {
	s2 := episodeDisc("Season 2 Disc 2",
		epEntry("2", "7", "S2 Ep 7", "0:22:07", "00007.mpls"),
		epEntry("2", "8", "S2 Ep 8", "0:22:08", "00008.mpls"),
		epEntry("2", "9", "S2 Ep 9", "0:36:14", "00009.mpls"),
	)
	s3 := episodeDisc("Season 3 Disc 2",
		epEntry("3", "7", "S3 Ep 7", "0:22:07", "00017.mpls"),
		epEntry("3", "8", "S3 Ep 8", "0:34:10", "00018.mpls"),
		epEntry("3", "9", "S3 Ep 9", "0:22:08", "00019.mpls"),
		epEntry("3", "10", "S3 Ep 10", "0:36:14", "00020.mpls"),
	)
	if extended {
		s2.Titles = append(s2.Titles, epEntry("2", "10", "S2 Ep 10", "0:22:06", "00010.mpls"))
		s3.Titles = append(s3.Titles, epEntry("3", "11", "S3 Ep 11", "0:22:06", "00021.mpls"))
	}
	if release == "Complete Series DVD" {
		for i := range s3.Titles {
			s3.Titles[i].SourceFile = fmt.Sprintf("%02d", i+1)
		}
	}
	return &fakeCatalog{nodes: []catalog.MediaNode{discMedia("Mislabeled Show", 0, discRelease(release, s2, s3))}}
}

func TestSubsequenceDoesNotSuppressAllSeasonRecoveryOrCollideWithConfirmedHistory(t *testing.T) {
	t.Run("fuzzy S2 subsequence does not suppress stronger S3 native DVD all-season recovery", func(t *testing.T) {
		// Mislabeled S2 DVD whose 4 titles match S3E07..E10 by exact native DVD (SourceFile, Duration),
		// while S2 happens to have a 3-of-4 runtime subsequence match.
		dvdTitles, _ := mislabeledDVD()
		cat := mislabeledCatalog("Complete Series DVD", false)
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
		defer svc.shutdown()
		svc.setDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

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
		// MakeMKV index 1 corresponds to physical title #5 (source "05"); fail extraction to record confirmed history.
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: t.TempDir(), seq: "72", uuid: "office-s7-d4-confirmed-t5",
			titles: dvdTitles, info: mkvInfo, catalog: cat, failIndex: 1,
		},
			model.ExtractItem{TitleNumber: 5, Kind: "Episode", Media: "The Office", Season: "7", Episode: "21", EpisodeTitle: "Michael's Last Dundies"},
		)
		byNum := suggestionsByTitle(t, rescan.Scan, 5, 6)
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
		// Extract #4=E20 (succeeds), #5=E21 (fails at MakeMKV index 1), #7=E22 (succeeds).
		// Implied starts conflict (20-0=20 vs 22-3=19), so confirmedStartEp==0 while confirmedTitleEps is populated.
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: t.TempDir(), seq: "73", uuid: "office-s7-d4-multi-confirmed",
			titles: dvdTitles, info: mkvInfo, catalog: cat, failIndex: 1,
		},
			model.ExtractItem{TitleNumber: 4, Kind: "Episode", Media: "The Office", Season: "7", Episode: "20", EpisodeTitle: "Training Day"},
			model.ExtractItem{TitleNumber: 5, Kind: "Episode", Media: "The Office", Season: "7", Episode: "21", EpisodeTitle: "Michael's Last Dundies"},
			model.ExtractItem{TitleNumber: 7, Kind: "Episode", Media: "The Office", Season: "7", Episode: "22", EpisodeTitle: "Goodbye, Michael"},
		)
		byNum := suggestionsByTitle(t, rescan.Scan, 5, 6)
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
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: t.TempDir(), seq: "74", uuid: "office-unknown-season-confirmed-t5",
			titles: dvdTitles, info: mkvInfo, catalog: cat, failIndex: 1,
		},
			model.ExtractItem{TitleNumber: 5, Kind: "Episode", Media: "The Office", Season: "7", Episode: "21", EpisodeTitle: "Michael's Last Dundies"},
		)
		byNum := suggestionsByTitle(t, rescan.Scan, 5, 6)
		if s5 := byNum[5]; s5.Episode != "21" || !s5.FromDiscHistory || s5.Selected {
			t.Fatalf("expected T5 restored from confirmed history on unknown-season scan, got %+v", s5)
		}
		if s6 := byNum[6]; s6.Selected || s6.Episode == "21" {
			t.Fatalf("unknown-season scan must NOT auto-select T6 as S07E21 when T5 is confirmed as S07E21: %+v", s6)
		}
	})

	t.Run("confirmed title after interleaved gap matches its real slot instead of rejecting E20-E22", func(t *testing.T) {
		outDir := seedSeasonFiles(t, "The Office", "Season 07",
			"The Office - S07e17 - Threat Level Midnight.mkv",
			"The Office - S07e18 - Todd Packer.mkv",
			"The Office - S07e19 - Garage Sale.mkv",
		)
		dvdTitles, mkvInfo := officeDVD("THE_OFFICE_S7_D4")
		cat := officeDiscFourCatalog()
		// Fail MakeMKV index 2 (physical title #6 = E21, after skipped #5).
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: outDir, seq: "75", uuid: "office-s7-d4-confirmed-t6-after-gap",
			titles: dvdTitles, info: mkvInfo, catalog: cat, failIndex: 2,
		},
			model.ExtractItem{TitleNumber: 6, Kind: "Episode", Media: "The Office", Season: "7", Episode: "21", EpisodeTitle: "Michael's Last Dundies"},
		)
		byNum := suggestionsByTitle(t, rescan.Scan, 4, 5, 6, 7)
		if byNum[4].Episode != "20" || byNum[6].Episode != "21" || byNum[7].Episode != "22" {
			t.Fatalf("expected E20/E21/E22 preserved after confirming T6=E21 past skipped T5, got T4=%+v T6=%+v T7=%+v", byNum[4], byNum[6], byNum[7])
		}
		if byNum[5].Episode != "" || byNum[5].Selected {
			t.Fatalf("skipped T5 must stay blank and unselected (must not get fallback E20), got %+v", byNum[5])
		}
	})

	t.Run("mislabeled S2 DVD prefers complete Blu-ray-sourced S3 ordered run over partial S2 subsequence", func(t *testing.T) {
		dvdTitles, _ := mislabeledDVD()
		cat := mislabeledCatalog("Complete Series Blu-ray", false)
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
		defer svc.shutdown()
		svc.setDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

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
		cat := mislabeledCatalog("Complete Series Blu-ray", false)
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: t.TempDir(), seq: "77", uuid: "mislabeled-bluray-s2-s3-confirmed-t2", volumeSet: "S2_D2_R1",
			titles: dvdTitles, info: mkvInfo, catalog: cat, failIndex: 1,
		},
			model.ExtractItem{TitleNumber: 2, Kind: "Episode", Media: "Mislabeled Show", Season: "3", Episode: "9", EpisodeTitle: "S3 Ep 9"},
		)
		byNum := suggestionsByTitle(t, rescan.Scan, 1, 2, 3, 4)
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
		cat := mislabeledCatalog("Complete Series Blu-ray", true)
		// MakeMKV index 2 corresponds to physical title #3; fail extraction of T3=S03E09.
		rescan := scanFailAndRescan(t, dvdFailure{
			outDir: t.TempDir(), seq: "78", uuid: "mislabeled-5title-confirmed-t3", volumeSet: "S2_D2_R1",
			titles: dvdTitles, info: mkvInfo, catalog: cat, failIndex: 2,
		},
			model.ExtractItem{TitleNumber: 3, Kind: "Episode", Media: "Mislabeled Show", Season: "3", Episode: "9", EpisodeTitle: "S3 Ep 9"},
		)
		byNum := suggestionsByTitle(t, rescan.Scan, 1, 2, 3, 4, 5)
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
			primaryNodes: []catalog.MediaNode{discMedia("Gap Sitcom", 2005, discRelease("Season 8 Blu-ray",
				episodeDisc("Season 8 Disc 1",
					epEntry("8", "1", "Ep 1", "0:22:08", ""),
					epEntry("8", "2", "Ep 2", "0:22:09", ""),
					epEntry("8", "3", "Ep 3", "0:22:07", ""),
					epEntry("8", "4", "Ep 4", "0:22:06", ""),
					epEntry("8", "5", "Ep 5", "0:22:07", ""),
					catalog.EntryNode{Duration: "0:05:56", Item: &catalog.ItemNode{Season: "8", Title: "Del 1", Type: "DeletedScene"}},
					catalog.EntryNode{Duration: "0:04:01", Item: &catalog.ItemNode{Season: "8", Title: "Del 2", Type: "DeletedScene"}},
				),
				episodeDisc("Season 8 Disc 2",
					epEntry("8", "7", "Ep 7", "0:22:09", ""),
					epEntry("8", "8", "Ep 8", "0:22:08", ""),
				)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Gap Sitcom", 2005, "", "8", "Ep 1", "Ep 2", "Ep 3", "Ep 4", "Ep 5", "Doomsday", "Ep 7", "Ep 8")},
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
		defer svc.shutdown()
		dvdTitles, _ := makeSixEpDVDLayout()
		dvdTitles = append(dvdTitles,
			model.Title{Number: 15, Seconds: 356, Chapters: 2, Source: "15", Parts: []uint64{9100000}, CellSig: "vts15:1-1"},
			model.Title{Number: 16, Seconds: 241, Chapters: 2, Source: "16", Parts: []uint64{9200000}, CellSig: "vts16:1-1"},
		)
		svc.setDVDReader(func(_ string) ([]model.Title, error) { return dvdTitles, nil })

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
			primaryNodes: []catalog.MediaNode{discMedia("Partial Picker Show", 2012, discRelease("Season 8 Blu-ray", episodeDisc("Season 8 Disc 1",
				epEntry("8", "1", "Ep 1", "0:22:08", ""),
				epEntry("8", "2", "Ep 2", "0:22:09", ""),
				epEntry("8", "4", "Ep 4", "0:22:07", ""),
			)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Partial Picker Show", 2012, "", "8", "Ep 1", "Ep 2", "Ep 3", "Ep 4")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{1328, 5}, {1329, 5}}, 10))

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
		outDir := seedSeasonFiles(t, "Tail Missing Show", "Season 08",
			"Tail Missing Show - S08e01 - Ep 1.mkv",
			"Tail Missing Show - S08e02 - Ep 2.mkv",
			"Tail Missing Show - S08e03 - Ep 3.mkv",
		)
		cat := &fakeEpisodeFallbackCatalog{
			primaryNodes: []catalog.MediaNode{discMedia("Tail Missing Show", 2013, discRelease("Season 8 Blu-ray", episodeDisc("Season 8 Disc 1",
				epEntry("8", "1", "Ep 1", "0:22:08", ""),
				epEntry("8", "2", "Ep 2", "0:22:08", ""),
				epEntry("8", "3", "Ep 3", "0:22:08", ""),
			)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Tail Missing Show", 2013, "", "8", "Ep 1", "Ep 2", "Ep 3", "Ep 4", "Ep 5")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{1328, 5}, {1328, 5}}, 10))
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
			primaryNodes: []catalog.MediaNode{discMedia("The Office", 2005, discRelease("2020 Complete Series Blu-ray", episodeDisc("Season One Disc One",
				epEntry("1", "1", "Pilot", "0:22:08", ""),
				epEntry("1", "2", "Diversity Day", "0:22:09", ""),
			))),
				discMedia("The Office", 2001, discRelease("UK Stub", episodeDisc("",
					epEntry("1", "1", "Downsize Stub", "0:00:07", ""),
				)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("The Office", 2001, "", "1", "Downsize", "Work Experience", "The Quiz")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{1328, 5}, {1329, 5}, {1327, 5}}, 15))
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
			primaryNodes: []catalog.MediaNode{discMedia("Two Part Premiere Show", 2016,
				discRelease("Season 1 Blu-ray", episodeDisc("Season 1 Disc 1",
					epEntry("1", "1-2", "Two-Part Premiere", "0:42:00", ""),
				)),
				discRelease("Season 1 Disc 2 Sibling", episodeDisc("Season 1 Disc 2",
					epEntry("1", "3", "Third Episode", "0:22:00", ""),
					epEntry("1", "4", "Fourth Episode", "0:22:00", ""),
				)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Two Part Premiere Show", 2016, "", "1", "Premiere Pt 1", "Premiere Pt 2", "Third Episode", "Fourth Episode")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{2520, 8}, {1320, 5}}, 13))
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

		svc.setDVDReader(playAllDVD([]dvdEpisode{{1320, 5}, {1320, 5}}, 10))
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
		primaryStub := []catalog.MediaNode{discMedia("The Office", 2005, discRelease("US Stub Release", episodeDisc("",
			epEntry("1", "1", "Pilot Stub", "0:00:07", ""),
		)))}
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
		dvdReader := playAllDVD([]dvdEpisode{{1328, 5}, {1329, 5}}, 10)

		catUK := &fakeEpisodeFallbackCatalog{
			primaryNodes:  primaryStub,
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("The Office", 2001, "", "1", "Downsize", "Work Experience")},
		}
		svcUK := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, catUK, fakeVerifier{})
		defer svcUK.shutdown()
		svcUK.setDVDReader(dvdReader)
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
			primaryNodes:  primaryStub,
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("The Office", 2005, "", "1", "Pilot", "Diversity Day")},
		}
		svcUS := New(Config{OutputDir: t.TempDir()}, dm, &fakeMKV{}, catUS, fakeVerifier{})
		defer svcUS.shutdown()
		svcUS.setDVDReader(dvdReader)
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
			primaryNodes: []catalog.MediaNode{discMedia("Untimed Combined Show", 2019, discRelease("Season 1 Metadata Release", episodeDisc("Season 1 Disc 1",
				epEntry("1", "1-2", "Two-Part Premiere", "", ""),
			)))},
			fallbackNodes: []catalog.MediaNode{tvmazeMedia("Untimed Combined Show", 2019, "", "1", "Premiere Pt 1", "Premiere Pt 2", "Third Episode")},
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
		defer svc.shutdown()
		svc.setDVDReader(playAllDVD([]dvdEpisode{{2520, 8}, {1320, 5}}, 13))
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
	defer svc.shutdown()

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
	defer svc.shutdown()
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
		if err := svc.Extract(model.ExtractRequest{ScanID: scan.ScanID, Items: []model.ExtractItem{bad}}); err == nil || !strings.Contains(err.Error(), "does not match a unique catalog bonus feature") {
			t.Fatalf("expected bonus mismatch for %+v, got %v", bad, err)
		}
	}
	for _, items := range [][]model.ExtractItem{
		{extra},
		{{TitleNumber: 1, Kind: "Episode", Media: "Edited Show", Season: "1", Episode: "1", EpisodeTitle: "Pilot"},
			{TitleNumber: 3, Kind: "DeletedScene", Media: "Show", EpisodeTitle: "Opening"}, extra},
	} {
		if err := svc.Extract(model.ExtractRequest{ScanID: scan.ScanID, Items: items}); err != nil {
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
