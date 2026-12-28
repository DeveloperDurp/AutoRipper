package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/drive"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

type lateSwapDrive struct {
	fakeDriveManager
	swapAt string
}

func (d *lateSwapDrive) RefreshAfterEvent(ctx context.Context, dev, seq, uuid string) (*model.DriveProps, error) {
	if _, err := os.Stat(d.swapAt); err == nil && dev == d.props.Device && seq == d.props.DiskSeq && uuid == d.props.FSUUID {
		return nil, drive.ErrDiscChanged
	}
	return nil, ctx.Err()
}

func TestExtractDestinationAndEject(t *testing.T) {
	for _, tc := range []string{"directory", "leaf link", "parent link", "blocked parent", "dangling root", "clean root", "existing", "rip then skip", "eject after skip", "swap after skip", "swap after publish"} {
		t.Run(tc, func(t *testing.T) {
			root := t.TempDir()
			const rel = "Movie/Movie.mkv"
			dest := filepath.Join(root, rel)
			output := root
			if tc == "dangling root" {
				output = filepath.Join(root, "dangling")
				if err := os.Symlink("missing", output); err != nil {
					t.Fatal(err)
				}
			}
			staging := t.TempDir()
			if tc == "clean root" {
				staging = ""
				output += "/alias/.."
			}
			dm := &lateSwapDrive{}
			dm.props = model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "u1", HasMedia: true, IsBluRay: true}
			mk := &fakeMKV{info: makemkv.InfoResult{Label: "Disc", Titles: []model.Title{{Number: 1, Seconds: 1800}}}}
			items := []model.ExtractItem{{TitleNumber: 1, Kind: "MainMovie", Media: "Movie"}}
			if tc == "rip then skip" {
				mk.info.Titles = append(mk.info.Titles, model.Title{Number: 2, Seconds: 2400})
				items = append([]model.ExtractItem{{TitleNumber: 2, Kind: "MainMovie", Media: "First"}}, items...)
			}
			if tc == "swap after skip" || tc == "eject after skip" {
				dm.props.DiskSeq = ""
			}
			s := New(Config{OutputDir: output, StagingDir: staging, AutoEject: tc != "existing" && tc != "clean root" && tc != "rip then skip"}, dm, mk, nil, nil)
			defer s.Shutdown()
			if err := s.Scan(context.Background(), ""); err != nil {
				t.Fatal(err)
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			parent := filepath.Dir(dest)
			switch tc {
			case "clean root":
				if s.cfg.StagingDir != root {
					t.Fatalf("default staging path %q differs from publication root %q", s.cfg.StagingDir, root)
				}
				outside := t.TempDir()
				must(os.Mkdir(filepath.Join(outside, "child"), 0755))
				must(os.Symlink(filepath.Join(outside, "child"), filepath.Join(root, "alias")))
				must(os.Mkdir(filepath.Join(outside, "Movie"), 0755))
				must(os.WriteFile(filepath.Join(outside, rel), []byte("outside"), 0644))
			case "directory":
				must(os.MkdirAll(dest, 0755))
			case "leaf link":
				must(os.Mkdir(parent, 0755))
				must(os.Symlink("missing", dest))
			case "parent link":
				target := t.TempDir()
				must(os.WriteFile(filepath.Join(target, "Movie.mkv"), []byte("outside"), 0644))
				must(os.Symlink(target, parent))
			case "blocked parent":
				must(os.WriteFile(parent, nil, 0644))
			case "existing", "rip then skip", "swap after skip", "eject after skip":
				must(os.Mkdir(parent, 0755))
				must(os.WriteFile(dest, []byte("original"), 0644))
			}
			if strings.HasPrefix(tc, "swap") {
				dm.swapAt = dest
			}
			must(s.Extract(context.Background(), model.ExtractRequest{
				ScanID: s.State().Scan.ScanID,
				Items:  items,
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			must(s.WaitWorkers(ctx))
			st := s.State()
			p := st.Progress
			if dm.ejected != (tc == "eject after skip") {
				t.Fatalf("unexpected eject state: %v, %s", dm.ejected, st.Message)
			}
			switch tc {
			case "clean root":
				if st.Phase != "done" || len(p.Completed) != 1 {
					t.Fatalf("wrong output root: %+v", p)
				}
			case "dangling root":
				if st.Phase != "error" || p.CurrentTitle != "" {
					t.Fatalf("did not reject root before ripping: %+v", p)
				}
				return
			case "rip then skip":
				if st.Phase != "done" || len(p.Completed) != 1 || len(p.Skipped) != 1 || p.CurrentIndex != 2 || p.CurrentDest != rel || p.CurrentTitle != "Movie.mkv" {
					t.Fatalf("progress did not advance to the skipped file: %+v", p)
				}
			case "existing":
				if st.Phase != "done" || len(p.Skipped) != 1 || len(st.Scan.Suggestions) != 1 {
					t.Fatalf("expected one skip, got %+v", st)
				}
				if sg := st.Scan.Suggestions[0]; !sg.Exists || sg.Selected || sg.PlexPath != rel || sg.Media != "Movie" {
					t.Fatalf("stale suggestion: %+v", sg)
				}
			case "eject after skip", "swap after skip":
				want := "Disc ejected."
				if tc == "swap after skip" {
					want = "Disc not ejected."
				}
				if st.Phase != "done" || st.Scan != nil || len(p.Skipped) != 1 || len(mk.indices) != 0 || !strings.Contains(st.Message, want) {
					t.Fatalf("wrong all-skipped outcome: %+v", st)
				}
			case "swap after publish":
				if st.Phase != "done" || st.Scan != nil || !strings.Contains(st.Message, "not ejected") || len(p.Completed) != 1 {
					t.Fatalf("wrong late swap outcome: %+v", st)
				}
			default:
				if st.Phase != "error" || len(p.Failed) != 1 || len(p.Skipped)+len(p.Completed) != 0 || p.CurrentTitle != "" {
					t.Fatalf("expected conflict before ripping: %+v", st)
				}
				return
			}
			data, err := os.ReadFile(dest)
			must(err)
			want := "original"
			if tc == "swap after publish" || tc == "clean root" {
				want = "mock-mkv-data"
			}
			if string(data) != want {
				t.Fatalf("saved %q, want %q", data, want)
			}
		})
	}
}
