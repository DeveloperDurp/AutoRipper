package service

import (
	"context"
	"os"
	"path/filepath"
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
