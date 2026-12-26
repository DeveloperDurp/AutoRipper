package service

import (
	"context"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestRejectedExtractionPreservesAutoEject(t *testing.T) {
	dm := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", HasMedia: true, IsBluRay: true}}
	mk := &fakeMKV{info: makemkv.InfoResult{Label: "Movie", Titles: []model.Title{{Number: 1, Seconds: 1800}}}}
	s := New(Config{OutputDir: t.TempDir(), AutoEject: true}, dm, mk, nil, nil)
	defer s.Shutdown()
	if err := s.Scan(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	before := s.State()
	off := false
	req := model.ExtractRequest{
		ScanID: before.Scan.ScanID, AutoEject: &off,
		Items: []model.ExtractItem{{TitleNumber: 1, Kind: "MainMovie", Media: "Movie"}, {TitleNumber: 999}},
	}
	if err := s.Extract(context.Background(), req); err == nil {
		t.Fatal("accepted an unknown second title")
	}
	if after := s.State(); !after.AutoEject || after.Revision != before.Revision {
		t.Fatalf("rejection changed auto-eject or revision: %v, %d", after.AutoEject, after.Revision)
	}
	req.Items = req.Items[:1]
	req.AutoEject = nil
	if err := s.Extract(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.WaitWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	if !dm.ejected {
		t.Fatal("next extraction did not inherit the original preference")
	}
}
