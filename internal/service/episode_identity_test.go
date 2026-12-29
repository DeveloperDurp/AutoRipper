package service

import (
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestConfirmedEpisodeBeatsDiscRuntimeWithoutPlayAll(t *testing.T) {
	for _, tc := range []struct{ name, media, episode string }{
		{"confirmed episode", "Show", "2"},
		{"edited show with conflicting episode", "Edited Show", "2"},
		{"edited show with matching episode", "Edited Show", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			drive := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", FSUUID: "show-disc", IsBluRay: true, HasMedia: true}}
			mkv := &fakeMKV{info: makemkv.InfoResult{Label: "SHOW_S1", Titles: []model.Title{{Number: 1, Seconds: 1230}, {Number: 2, Seconds: 1400}}}}
			entries := []catalog.EntryNode{
				{Duration: "0:20:30", Item: &catalog.ItemNode{Type: "Episode", Season: "1", Episode: "1", Title: "First"}},
				{Duration: "0:23:20", Item: &catalog.ItemNode{Type: "Episode", Season: "1", Episode: "2", Title: "Second"}},
			}
			cat := &fakeCatalog{nodes: []catalog.MediaNode{{Title: "Show", Releases: []catalog.ReleaseNode{{Discs: []catalog.DiscNode{{Titles: entries}}}}}}}
			svc := New(Config{OutputDir: t.TempDir()}, drive, mkv, cat, fakeVerifier{})
			defer svc.Shutdown()
			if err := svc.Scan(t.Context(), ""); err != nil {
				t.Fatal(err)
			}
			before := svc.State().Scan
			if len(before.Suggestions) != 2 || len(before.OrderNumbers) != 0 {
				t.Fatalf("expected two titles without Play All: %+v", before)
			}
			for i, ep := range []string{"1", "2"} {
				s := before.Suggestions[i]
				if s.Episode != ep || s.ConfidenceRank != model.RankDiscRuntime+2 || !s.Selected {
					t.Fatalf("missing initial runtime match: %+v", s)
				}
			}
			item := model.ExtractItem{TitleNumber: 1, Kind: "Episode", Media: tc.media, Season: "1", Episode: tc.episode, EpisodeTitle: "Confirmed"}
			extractConfirmedEpisode(t, svc, before.ScanID, item)
			if tc.media == "Show" {
				if err := svc.Relookup(t.Context(), "Show", 1); err != nil {
					t.Fatal(err)
				}
			} else if err := svc.Scan(t.Context(), ""); err != nil {
				t.Fatal(err)
			}
			got := svc.State().Scan.Suggestions
			if len(got) != 2 || got[0].Title.Number != 1 || got[0].Media != tc.media || got[0].Episode != tc.episode || !got[0].FromDiscHistory || !got[0].Exists || got[0].Selected || got[0].ConfidenceRank != 0 {
				t.Fatalf("runtime must not override the confirmed episode: %+v", got)
			}
			if tc.episode == "2" && (got[1].Selected || got[1].Episode == "2") {
				t.Fatalf("runtime must not duplicate the confirmed episode: %+v", got)
			}
			if tc.media != "Show" {
				if err := svc.Relookup(t.Context(), "Show", 1); err != nil {
					t.Fatal(err)
				}
				got = svc.State().Scan.Suggestions
				if len(got) != 2 || got[0].FromDiscHistory || got[0].Media != "Show" || got[0].Episode != "1" || got[0].ConfidenceRank != model.RankDiscRuntime+2 || !got[0].Selected {
					t.Fatalf("explicit lookup should honor the requested show: %+v", got)
				}
			}
		})
	}
}

func TestEditedShowHistoryAllowsExactSeasonRecovery(t *testing.T) {
	// The label says S2 but the catalog only knows about the second title, in S3.
	titles := []model.Title{{Number: 1, Seconds: 1230, Source: "01.mpls"}, {Number: 2, Seconds: 1400, Source: "02.mpls"}}
	drive := &fakeDriveManager{props: model.DriveProps{Device: "/dev/sr0", DiskSeq: "1", IsBluRay: true, HasMedia: true}}
	mkv := &fakeMKV{info: makemkv.InfoResult{Label: "SHOW_S2", GlobalDiscID: "disc-id", Titles: titles}}
	disc := catalog.DiscNode{GlobalDiscID: "disc-id", Titles: []catalog.EntryNode{
		{SourceFile: "02.mpls", Duration: "0:23:20", Item: &catalog.ItemNode{Type: "Episode", Season: "3", Episode: "2", Title: "Second"}},
	}}
	cat := &fakeCatalog{nodes: []catalog.MediaNode{{Title: "Show", Releases: []catalog.ReleaseNode{{Discs: []catalog.DiscNode{disc}}}}}}
	svc := New(Config{OutputDir: t.TempDir()}, drive, mkv, cat, fakeVerifier{})
	defer svc.Shutdown()
	if err := svc.Scan(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	before := svc.State().Scan
	if len(before.Suggestions) != 2 || before.Suggestions[1].ConfidenceRank != model.RankDiscID {
		t.Fatalf("missing original disc-ID match: %+v", before)
	}
	item := model.ExtractItem{TitleNumber: 1, Kind: "Episode", Media: "Edited Show", Season: "3", Episode: "1", EpisodeTitle: "First"}
	extractConfirmedEpisode(t, svc, before.ScanID, item)
	if err := svc.Scan(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	got := svc.State().Scan.Suggestions
	if len(got) != 2 || !got[0].FromDiscHistory || got[0].Media != item.Media || got[0].Selected || got[1].Season != "3" || got[1].Episode != "2" || !got[1].Selected || got[1].ConfidenceRank != model.RankDiscID {
		t.Fatalf("expected edited history and independent exact recovery: %+v", got)
	}
	if err := svc.Relookup(t.Context(), "", 2); err != nil {
		t.Fatal(err)
	}
	if got := svc.State().Scan.Suggestions; len(got) != 2 || got[0].FromDiscHistory || got[1].Selected || got[1].ConfidenceRank != 0 {
		t.Fatalf("explicit season must suppress recovery: %+v", got)
	}
}

func extractConfirmedEpisode(t *testing.T, svc *Service, scanID string, item model.ExtractItem) {
	t.Helper()
	if err := svc.Extract(t.Context(), model.ExtractRequest{ScanID: scanID, Items: []model.ExtractItem{item}}); err != nil {
		t.Fatal(err)
	}
	waitForPhase(t, svc, "done")
}

func TestRecoveredSeasonUsesItsOwnLibrary(t *testing.T) {
	episode := catalog.EntryNode{SourceFile: "01", Duration: "0:22:00", Item: &catalog.ItemNode{Type: "Episode", Title: "First", Season: "1", Episode: "1"}}
	disc := catalog.DiscNode{GlobalDiscID: "id", Titles: []catalog.EntryNode{episode}}
	cat := &fakeEpisodeFallbackCatalog{primaryNodes: []catalog.MediaNode{{Title: "Six Ep Show", Releases: []catalog.ReleaseNode{{Discs: []catalog.DiscNode{disc}}}}}}
	svc := New(Config{OutputDir: existingSixEpShow(t, 1)}, nil, nil, cat, nil)
	defer svc.Shutdown()
	scan := &model.DiscScan{Label: "SIX_EP_SHOW_S2_D2", GlobalDiscID: "id", Titles: []model.Title{{Number: 1, Source: "01", Seconds: 1320}}}
	svc.applyCatalog(t.Context(), scan, "", 0)
	if scan.Season != 1 || len(scan.SeasonEpisodes) != 1 || scan.SeasonEpisodes[0].Season != "1" || cat.fallbackCalls != 1 || cat.fallbackSeason != 1 {
		t.Fatalf("want recovered season 1 and supplement for existing E1, got %+v, catalog %+v", scan, cat)
	}
}
