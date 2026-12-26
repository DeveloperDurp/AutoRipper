package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/drive"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func newLifecycleService(t *testing.T, dm drive.Manager, mk makemkv.Runner) *Service {
	t.Helper()
	svc := New(Config{OutputDir: t.TempDir(), PollInterval: time.Millisecond}, dm, mk, nil, nil)
	t.Cleanup(svc.Shutdown)
	return svc
}

func TestScanFallbackMetadata(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		dvd                    bool
		label, volume, wantAlt string
	}{
		{"DVD volume set", true, "FS", "Volume", "Volume"},
		{"DVD filesystem", true, "FS", "", "FS"},
		{"Blu-ray filesystem", false, "FS", "Volume", "FS"},
		{"MakeMKV alternate", false, "Main", "", "Alternate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dm := &fakeDriveManager{props: model.DriveProps{Device: "drive", IsDVD: tc.dvd, IsBluRay: true, FSLabel: tc.label, VolumeSet: tc.volume}}
			mk := &fakeMKV{info: makemkv.InfoResult{
				Label: "Main", AltLabel: "Alternate", GlobalDiscID: "gid", Medium: "disc",
				Titles: []model.Title{{Number: 7}}, Warnings: []string{"warning"},
			}}
			svc := newLifecycleService(t, dm, mk)
			svc.SetDVDReader(func(string) ([]model.Title, error) { return nil, errors.New("bad IFO") })
			if err := svc.Scan(t.Context(), ""); err != nil {
				t.Fatal(err)
			}
			st := svc.State()
			scan := st.Scan
			if scan == nil || scan.NativeDVD || scan.Label != "Main" || scan.AltLabel != tc.wantAlt || scan.GlobalDiscID != "gid" ||
				scan.Medium != "disc" || len(scan.Titles) != 1 || scan.Titles[0].Number != 7 {
				t.Fatalf("unexpected fallback scan: %+v", scan)
			}
			wantLog := "Scanning drive with MakeMKV (this may take ~30–60s on Blu-ray)..."
			wantWarnings := []string{"warning"}
			if tc.dvd {
				wantLog = "Scanning drive with MakeMKV..."
				wantWarnings = []string{"Direct DVD IFO read fell back to MakeMKV: bad IFO", "warning"}
			}
			if !slices.Equal(scan.Warnings, wantWarnings) || !strings.Contains(strings.Join(st.Logs, "\n"), wantLog) {
				t.Fatalf("warnings=%q logs=%q", scan.Warnings, st.Logs)
			}
		})
	}
}

func TestSlowSubscriberKeepsLatestRevision(t *testing.T) {
	svc := newLifecycleService(t, nil, nil)
	ch, unsubscribe := svc.Subscribe()
	defer unsubscribe()
	for range cap(ch) {
		svc.addLog("update")
	}
	want := svc.State().Revision
	if len(ch) != cap(ch) || len(ch) == 0 {
		t.Fatalf("queued %d of %d frames", len(ch), cap(ch))
	}
	for len(ch) > 0 {
		if st := <-ch; st.Revision != want-uint64(len(ch)) {
			t.Fatalf("received revision %d with %d frames left, latest %d", st.Revision, len(ch), want)
		}
	}
}

func TestCancelledScanCannotPublishReady(t *testing.T) {
	for _, mode := range []string{"accepted cancel", "parent context"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dm := &fakeDriveManager{props: model.DriveProps{Device: "drive", IsDVD: true}}
			svc := newLifecycleService(t, dm, nil)
			svc.SetDVDReader(func(string) ([]model.Title, error) {
				if mode == "accepted cancel" {
					// Hold off context propagation to model Cancel after it marks the
					// operation but before it invokes the real cancel function.
					svc.mu.Lock()
					svc.activeCancel = func() {}
					svc.mu.Unlock()
					if !svc.Cancel() {
						t.Fatal("scan cancellation was rejected")
					}
				} else {
					cancel()
				}
				return []model.Title{{Number: 1, Seconds: 3600}}, nil
			})
			err := svc.Scan(ctx, "")
			st := svc.State()
			if !errors.Is(err, context.Canceled) || st.Phase != "error" || st.Scan != nil || svc.Cancel() {
				t.Fatalf("Scan = %v, phase=%q scan=%+v", err, st.Phase, st.Scan)
			}
		})
	}
}

func newScannedService(t *testing.T, dm drive.Manager) *Service {
	t.Helper()
	mk := &fakeMKV{info: makemkv.InfoResult{Titles: []model.Title{{Number: 1, Seconds: 3600}}}}
	svc := newLifecycleService(t, dm, mk)
	if err := svc.Scan(t.Context(), "Movie"); err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestCancelledRelookupKeepsScan(t *testing.T) {
	svc := newScannedService(t, &fakeDriveManager{})
	before := svc.State()
	bc := &blockingCatalog{started: make(chan struct{})}
	svc.catalog = bc
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.Relookup(ctx, "Other", 2) }()
	select {
	case <-bc.started:
		cancel()
	case <-ctx.Done():
		t.Fatal("catalog lookup never started")
	}
	select {
	case err := <-done:
		after := svc.State()
		if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(before.Scan, after.Scan) || before.Message != after.Message {
			t.Fatalf("Relookup = %v, message=%q scan=%+v", err, after.Message, after.Scan)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled lookup did not return")
	}
}

type resettingDrive struct {
	fakeDriveManager
	resets int
}

func (d *resettingDrive) RefreshAfterEvent(_ context.Context, _, seq, _ string) (*model.DriveProps, error) {
	if d.resets == 0 {
		return nil, nil
	}
	d.resets--
	next := d.props
	next.DiskSeq = seq + "0"
	return &next, nil
}

func TestNativeScanRetriesOneReset(t *testing.T) {
	for _, resets := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d resets", resets), func(t *testing.T) {
			dm := &resettingDrive{resets: resets}
			dm.props = model.DriveProps{Device: "drive", FSUUID: "uuid", DiskSeq: "1", IsDVD: true, IsBluRay: true}
			svc := newLifecycleService(t, dm, nil)
			reads := 0
			svc.SetDVDReader(func(string) ([]model.Title, error) {
				reads++
				return []model.Title{{Number: reads, Seconds: 3600}}, nil
			})
			err := svc.Scan(t.Context(), "")
			st := svc.State()
			if reads != 2 || dm.resets != 0 {
				t.Fatalf("reads=%d unobserved resets=%d", reads, dm.resets)
			}
			if resets == 2 {
				if err == nil || err.Error() != "repeated drive resets interrupted disc scan" || st.Phase != "error" || st.Scan != nil {
					t.Fatalf("Scan = %v, phase=%q scan=%+v", err, st.Phase, st.Scan)
				}
			} else if err != nil || st.Phase != "ready" || st.Scan == nil || !st.Scan.NativeDVD || st.Scan.DiskSeq != "10" ||
				len(st.Scan.Titles) != 1 || st.Scan.Titles[0].Number != 2 {
				t.Fatalf("Scan = %v, phase=%q scan=%+v", err, st.Phase, st.Scan)
			}
		})
	}
}

func TestWatcherDistinguishesRemovalFromDetectionErrors(t *testing.T) {
	for _, tc := range []struct {
		cause   error
		removed bool
	}{
		{drive.ErrNoDisc, true},
		{drive.ErrTrayOpen, true},
		{drive.ErrDriveNotReady, false},
		{drive.ErrDiscUnreadable, false},
		{drive.ErrMultipleDisc, false},
		{errors.New("probe failed"), false},
	} {
		t.Run(tc.cause.Error(), func(t *testing.T) {
			props := model.DriveProps{Device: "drive", FSUUID: "uuid"}
			dm := &swappableDrive{get: func() (model.DriveProps, error) { return props, nil }}
			svc := newScannedService(t, dm)
			before := svc.State()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			probes := 0
			dm.get = func() (model.DriveProps, error) {
				probes++
				if probes == 3 {
					cancel()
				}
				return model.DriveProps{}, fmt.Errorf("drive: %w", tc.cause)
			}
			svc.StartWatcher(ctx)
			if probes != 3 {
				t.Fatalf("got %d probes", probes)
			}
			st := svc.State()
			if tc.removed {
				if st.Scan != nil || st.Phase != "idle" || svc.lastSeenKey != "" || !strings.Contains(st.Message, "Disc removed") {
					t.Fatalf("missing removal: %+v", st)
				}
			} else if !reflect.DeepEqual(st.Scan, before.Scan) || st.Phase != "ready" || svc.lastSeenKey != discIdentityKey(props) ||
				strings.Count(strings.Join(st.Logs, "\n"), tc.cause.Error()) != 1 {
				t.Fatalf("expected preserved scan and one warning: %+v", st)
			}
		})
	}
}

func TestWatcherIgnoresStaleRemoval(t *testing.T) {
	dm := &swappableDrive{get: func() (model.DriveProps, error) {
		return model.DriveProps{Device: "drive", FSUUID: "old"}, nil
	}}
	svc := newScannedService(t, dm)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var freshID string
	probes := 0
	dm.get = func() (model.DriveProps, error) {
		probes++
		switch probes {
		case 1: // Complete a manual scan before the watcher receives its older result.
			if err := svc.Scan(ctx, "Replacement"); err != nil {
				t.Fatal(err)
			}
			freshID = svc.State().Scan.ScanID
			return model.DriveProps{}, fmt.Errorf("drive: %w", drive.ErrNoDisc)
		case 2: // The nested manual scan.
			return model.DriveProps{Device: "drive", FSUUID: "new"}, nil
		default: // The next watcher poll proves the first one finished.
			cancel()
			return model.DriveProps{}, ctx.Err()
		}
	}
	svc.StartWatcher(ctx)
	st := svc.State()
	if probes != 3 || st.Phase != "ready" || st.Scan == nil || st.Scan.ScanID != freshID || st.Scan.FSUUID != "new" {
		t.Fatalf("stale removal after %d probes: phase=%q scan=%+v", probes, st.Phase, st.Scan)
	}
}

func TestEjectRestoresStateOnDetectionFailure(t *testing.T) {
	dm := &blockingEjectDrive{detectErr: fmt.Errorf("probe: %w", drive.ErrMultipleDisc)}
	svc := newLifecycleService(t, dm, nil)
	before := svc.State()
	if err := svc.Eject(t.Context()); !errors.Is(err, drive.ErrMultipleDisc) {
		t.Fatalf("lost detection error: %v", err)
	}
	dm.detectErr = nil
	if err := svc.Eject(t.Context()); err == nil || err.Error() != "no optical drive found to eject" {
		t.Fatalf("empty device: %v", err)
	}
	if st := svc.State(); st.Phase != before.Phase || st.Message != before.Message {
		t.Fatalf("eject rollback: %+v", st)
	}
}
