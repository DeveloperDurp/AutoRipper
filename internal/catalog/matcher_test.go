package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestTitleHintAndSeasonParsing(t *testing.T) {
	cases := []struct {
		in     string
		hint   string
		season int
		disc   int
	}{
		{"A_SHOW_S02D03", "A SHOW", 2, 3},
		{"House of the Dragon The Complete Third Season: Disc 1", "House of the Dragon", 3, 1},
		{"HOUSE_OF_THE_DRAGON_S3_D1", "HOUSE OF THE DRAGON", 3, 1},
		{"Game of Thrones: Season Four Disc 2", "Game of Thrones", 4, 2},
		{"INTERSTELLAR (2014)", "INTERSTELLAR", 0, 0},
		{"VIDEO_TS", "", 0, 0},
	}
	for _, tc := range cases {
		if got := TitleHint(tc.in); got != tc.hint {
			t.Errorf("TitleHint(%q) = %q, want %q", tc.in, got, tc.hint)
		}
		if got := ParseSeason(tc.in); got != tc.season {
			t.Errorf("ParseSeason(%q) = %d, want %d", tc.in, got, tc.season)
		}
		if got := ParseDiscNumber(tc.in); got != tc.disc {
			t.Errorf("ParseDiscNumber(%q) = %d, want %d", tc.in, got, tc.disc)
		}
	}
}

func TestCrossEditionTwoEpisodeBluRay(t *testing.T) {
	// 4K Steelbook catalog entries vs 1080p Blu-ray scan (House of the Dragon S3 Disc 1).
	nodes := []MediaNode{{
		Title: "House of the Dragon",
		Year:  2022,
		Releases: []ReleaseNode{{
			Title: "The Complete Third Season 4K Steelbook",
			Discs: []DiscNode{
				{
					Name:         "Disc 1",
					GlobalDiscID: "1FAC30DB9A1B25577584BAB0EB37668510F9B9DD",
					Titles: []EntryNode{
						{SourceFile: "00801.mpls", Duration: "1:05:40", Size: 39889127424, Item: &ItemNode{Type: "Episode", Title: "Salt and Sea, Fire and Blood", Season: "3", Episode: "1"}},
						{SourceFile: "00802.mpls", Duration: "1:04:02", Size: 38722652160, Item: &ItemNode{Type: "Episode", Title: "Queen's Landing", Season: "3", Episode: "2"}},
						{SourceFile: "00203.mpls", Duration: "0:33:14", Size: 3630071808, Item: &ItemNode{Type: "Extra", Title: "The House That Dragons Built S3 E1", Season: "0", Episode: "74"}},
						{SourceFile: "00204.mpls", Duration: "0:31:17", Size: 3412359168, Item: &ItemNode{Type: "Extra", Title: "The House That Dragons Built S3 E2", Season: "0", Episode: "75"}},
					},
				},
				{
					Name:         "Disc 2",
					GlobalDiscID: "DF106E9600934D36E8FD715DE2CFA07C4FF66A84",
					Titles: []EntryNode{
						{SourceFile: "00801.mpls", Duration: "0:56:24", Size: 39697606656, Item: &ItemNode{Type: "Episode", Title: "Rhaenyra Triumphant", Season: "3", Episode: "3"}},
						{SourceFile: "00802.mpls", Duration: "1:01:30", Size: 43335383040, Item: &ItemNode{Type: "Episode", Title: "Tumbleton", Season: "3", Episode: "4"}},
					},
				},
			},
		}},
	}}

	scan1080p := []model.Title{
		{Number: 4, Seconds: 3939, Source: "00901.mpls", Size: 16807077888},
		{Number: 8, Seconds: 3841, Source: "00902.mpls", Size: 16269238272},
		{Number: 9, Seconds: 1994, Source: "01318.mpls", Size: 3634243584},
		{Number: 10, Seconds: 1877, Source: "01319.mpls", Size: 3416420352},
		{Number: 11, Seconds: 19, Source: "01065.m2ts", Size: 14751744},
	}

	choices := MatchCatalog(nodes, scan1080p, nil, 3, "", 0)
	sugs := BuildSuggestions(scan1080p, nil, 0, choices, "House of the Dragon The Complete Third Season: Disc 1", "House of the Dragon", "")

	selected := map[int]string{}
	for _, s := range sugs {
		if s.Selected {
			selected[s.Title.Number] = s.PlexPath
		}
	}
	if len(selected) != 2 {
		t.Fatalf("expected 2 selected episodes, got %v", selected)
	}
	if selected[4] != "House of the Dragon/Season 03/House of the Dragon - S03e01 - Salt and Sea, Fire and Blood.mkv" {
		t.Fatalf("unexpected S03e01 path: %q", selected[4])
	}
	if selected[8] != "House of the Dragon/Season 03/House of the Dragon - S03e02 - Queen's Landing.mkv" {
		t.Fatalf("unexpected S03e02 path: %q", selected[8])
	}
}

func TestDuplicatePlaylistSafetyAndEqualRuntimeRejection(t *testing.T) {
	// Duplicate playlist with identical runtime for S03E01 must NOT be auto-selected!
	nodes := []MediaNode{{
		Title: "House of the Dragon",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{Duration: "1:05:40", Item: &ItemNode{Type: "Episode", Title: "Salt and Sea", Season: "3", Episode: "1"}},
					{Duration: "1:04:02", Item: &ItemNode{Type: "Episode", Title: "Queen's Landing", Season: "3", Episode: "2"}},
				},
			}},
		}},
	}}
	dupScan := []model.Title{
		{Number: 4, Seconds: 3939, Source: "00901.mpls"},
		{Number: 5, Seconds: 3939, Source: "00905.mpls"},
		{Number: 8, Seconds: 3841, Source: "00902.mpls"},
	}
	ch := MatchCatalog(nodes, dupScan, nil, 3, "", 0)
	sugs := BuildSuggestions(dupScan, nil, 0, ch, "HOTD", "House of the Dragon", "")
	for _, s := range sugs {
		if (s.Title.Number == 4 || s.Title.Number == 5) && s.Selected {
			t.Fatalf("duplicate playlist title #%d should NOT be auto-selected", s.Title.Number)
		}
		if s.Title.Number == 8 && !s.Selected {
			t.Fatal("unique title #8 should be selected")
		}
	}

	// Equal-runtime episodes on a disc must NOT trigger disc-level runtime match (e.g. Moroccan Christmas & The Duel).
	eqNodes := []MediaNode{{
		Title: "The Office",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "Moroccan Christmas", Season: "5", Episode: "10"}},
					{Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "The Duel", Season: "5", Episode: "11"}},
				},
			}},
		}},
	}}
	eqScan := []model.Title{{Number: 6, Seconds: 1298}, {Number: 9, Seconds: 1298}}
	if got := MatchCatalog(eqNodes, eqScan, nil, 5, "", 0); len(got) != 0 {
		t.Fatalf("expected empty match for equal-runtime disc without Play All, got %+v", got)
	}
}

func TestDiscIDPriorityOverIdenticalPlaylistSize(t *testing.T) {
	nodes := []MediaNode{{
		Title: "Sample",
		Year:  2000,
		Releases: []ReleaseNode{
			{Discs: []DiscNode{{GlobalDiscID: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", Titles: []EntryNode{{SourceFile: "00001.mpls", SegmentMap: "42", Size: 5000, Duration: "0:21:00", Item: &ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "1"}}}}}},
			{Discs: []DiscNode{{GlobalDiscID: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", Titles: []EntryNode{{SourceFile: "00001.mpls", SegmentMap: "42", Size: 5000, Duration: "0:21:00", Item: &ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "2"}}}}}},
		},
	}}
	scan := []model.Title{{Number: 3, Seconds: 1260, Source: "00001.mpls", Segments: "42", Size: 5000}}

	// With matching GID, S01E01 wins cleanly at RankDiscID.
	ch := MatchCatalog(nodes, scan, nil, 0, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", 0)
	sugs := BuildSuggestions(scan, nil, 0, ch, "SAMPLE", "Sample", "")
	if len(sugs) != 1 || !sugs[0].Selected || sugs[0].Episode != "1" {
		t.Fatalf("expected S01E01 selected via GID, got %+v", sugs)
	}

	// Without GID, both tie at RankCatalog -> must be flagged ambiguous!
	ch2 := MatchCatalog(nodes, scan, nil, 0, "", 0)
	sugs2 := BuildSuggestions(scan, nil, 0, ch2, "SAMPLE", "Sample", "")
	if len(sugs2) != 1 || sugs2[0].Selected || sugs2[0].Confidence != "ambiguous" {
		t.Fatalf("expected ambiguous without GID, got %+v", sugs2)
	}
}

func TestTheDiscDBCacheFallback(t *testing.T) {
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"mediaItems":{"nodes":[{"title":"Interstellar","year":2014,"releases":[]}]}}}`))
	}))
	defer srv.Close()

	client := NewTheDiscDBClient(t.TempDir())
	client.Endpoint = srv.URL

	nodes, src, err := client.Lookup(context.Background(), "Interstellar", false)
	if err != nil || src != "live" || len(nodes) != 1 {
		t.Fatalf("live lookup failed: nodes=%v src=%q err=%v", nodes, src, err)
	}

	fail = true
	nodes, src, err = client.Lookup(context.Background(), "Interstellar", false)
	if err != nil || src != "cache" || len(nodes) != 1 || nodes[0].Title != "Interstellar" {
		t.Fatalf("cache fallback failed: nodes=%v src=%q err=%v", nodes, src, err)
	}
}

func TestTitleZeroIncludedWhenNoPlayAll(t *testing.T) {
	// MakeMKV titles are 0-based; Title #0 must never be treated as Play All when playAllNum == 0.
	movieNodes := []MediaNode{{
		Title: "Interstellar",
		Year:  2014,
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{{
					Duration: "2:49:03",
					Item:     &ItemNode{Type: "MainMovie", Title: "Interstellar"},
				}},
			}},
		}},
	}}
	movieScan := []model.Title{{Number: 0, Seconds: 10143, Source: "00000.mpls"}}
	ch := MatchCatalog(movieNodes, movieScan, nil, 0, "", 0)
	sugs := BuildSuggestions(movieScan, nil, 0, ch, "INTERSTELLAR", "Interstellar", "")
	if len(sugs) != 1 || sugs[0].Title.Number != 0 || !sugs[0].Selected || sugs[0].IsPlayAll {
		t.Fatalf("expected Title #0 movie suggestion selected, got %+v", sugs)
	}

	// Also verify 2-episode cross-edition Blu-ray starting at Title #0.
	epNodes := []MediaNode{{
		Title: "Mini Series",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{Duration: "0:50:00", Item: &ItemNode{Type: "Episode", Title: "Part 1", Season: "1", Episode: "1"}},
					{Duration: "0:55:00", Item: &ItemNode{Type: "Episode", Title: "Part 2", Season: "1", Episode: "2"}},
				},
			}},
		}},
	}}
	epScan := []model.Title{
		{Number: 0, Seconds: 3000, Source: "00000.mpls"},
		{Number: 1, Seconds: 3300, Source: "00001.mpls"},
	}
	ch2 := MatchCatalog(epNodes, epScan, nil, 1, "", 0)
	sugs2 := BuildSuggestions(epScan, nil, 0, ch2, "MINI_SERIES_S1_D1", "Mini Series", "")
	if len(sugs2) != 2 || sugs2[0].Title.Number != 0 || !sugs2[0].Selected || sugs2[0].Episode != "1" {
		t.Fatalf("expected Title #0 episode S01E01 selected, got %+v", sugs2)
	}
}

func TestParseDiscNumberOrdinals(t *testing.T) {
	cases := map[string]int{
		"S5_D5_R1":               5,
		"Disc One":               1,
		"Season Five Disc Four":  4,
		"The Office: Disk Three": 3,
		"Show (Disc 1)":          1,
		"SHOW_DISC-1":            1,
		"Show Disc #2":           2,
		"SHOW.DISC.3":            3,
		"SHOW_S1-D1":             1,
		"SHOW_S1DISC1":           1,
		"SHOW_S1DISK2":           2,
		"R2-D2":                  0,
		"BD1":                    0,
		"Season 2":               0,
	}
	for in, want := range cases {
		if got := ParseDiscNumber(in); got != want {
			t.Errorf("ParseDiscNumber(%q) = %d, want %d", in, got, want)
		}
	}
}

func officeSeason5Nodes() []MediaNode {
	return []MediaNode{{
		Title: "The Office",
		Year:  2005,
		Releases: []ReleaseNode{
			{
				Title: "2021 Season 5 Blu-ray",
				Discs: []DiscNode{
					{
						Name: "Season Five Disc Three",
						Titles: []EntryNode{
							{SourceFile: "00022.mpls", Duration: "0:21:39", Item: &ItemNode{Type: "Episode", Title: "Blood Drive", Season: "5", Episode: "16"}},
							{SourceFile: "00023.mpls", Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "Golden Ticket", Season: "5", Episode: "17"}},
							{SourceFile: "00024.mpls", Duration: "0:21:39", Item: &ItemNode{Type: "Episode", Title: "New Boss", Season: "5", Episode: "18"}},
							{SourceFile: "00025.mpls", Duration: "0:21:37", Item: &ItemNode{Type: "Episode", Title: "Two Weeks", Season: "5", Episode: "19"}},
						},
					},
					{
						Name: "Season Five Disc Four",
						Titles: []EntryNode{
							{SourceFile: "00020.mpls", Duration: "0:21:28", Item: &ItemNode{Type: "Episode", Title: "Dream Team", Season: "5", Episode: "20"}},
							{SourceFile: "00021.mpls", Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "Michael Scott Paper Company", Season: "5", Episode: "21"}},
							{SourceFile: "00022.mpls", Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "Heavy Competition", Season: "5", Episode: "22"}},
							{SourceFile: "00023.mpls", Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "Broke", Season: "5", Episode: "23"}},
							{SourceFile: "00024.mpls", Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "Casual Friday", Season: "5", Episode: "24"}},
							{SourceFile: "00025.mpls", Duration: "0:21:39", Item: &ItemNode{Type: "Episode", Title: "Cafe Disco", Season: "5", Episode: "25"}},
							{SourceFile: "00026.mpls", Duration: "0:21:38", Item: &ItemNode{Type: "Episode", Title: "Company Picnic", Season: "5", Episode: "26"}},
							{SourceFile: "00060.mpls", Duration: "0:02:31", Item: &ItemNode{Type: "Extra", Title: "XLIII Football Championship Promos", Season: "5"}},
							{SourceFile: "00080.mpls", Duration: "0:20:18", Item: &ItemNode{Type: "Extra", Title: "Webisodes", Season: "5"}},
							{SourceFile: "00104.m2ts", Duration: "0:14:48", Item: &ItemNode{Type: "Extra", Title: "Gag Reel", Season: "5"}},
							{SourceFile: "00105.m2ts", Duration: "0:08:45", Item: &ItemNode{Type: "Extra", Title: "100 Episodes, 100 Moments", Season: "5"}},
							{SourceFile: "00106.m2ts", Duration: "0:30:02", Item: &ItemNode{Type: "Extra", Title: "Academy of Television Arts & Sciences Presents The Office", Season: "5"}},
						},
					},
				},
			},
			{
				Title: "The Complete Series - Superfan Extended Episodes",
				Discs: []DiscNode{{
					Name: "Season 5 Disc 4",
					Titles: []EntryNode{
						{SourceFile: "00007.mpls", Duration: "0:34:10", Item: &ItemNode{Type: "Episode", Title: "Broke", Season: "5", Episode: "23"}},
					},
				}},
			},
		},
	}}
}

func TestFlatRuntimeOfficeSeason5Disc5WithExtrasAndOutputDir(t *testing.T) {
	nodes := officeSeason5Nodes()
	titles := []model.Title{
		{Number: 1, Seconds: 1300, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1299, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1300, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 5193, Chapters: 17, Source: "04"},
		{Number: 6, Seconds: 1298, Chapters: 5, Source: "06"},
		{Number: 17, Seconds: 889, Chapters: 2, Source: "17"},
		{Number: 18, Seconds: 526, Chapters: 2, Source: "18"},
		{Number: 19, Seconds: 1801, Chapters: 2, Source: "19"},
		{Number: 22, Seconds: 152, Chapters: 3, Source: "22"},
		{Number: 30, Seconds: 1218, Chapters: 3, Source: "30"},
	}
	order := []model.Title{titles[0], titles[1], titles[2], titles[4]}

	// 1. Empty outputDir: extras corroborate final Blu-ray disc + Disc 5 -> pre-fills E23..E26 as "possible" (unselected) + labels extras.
	ch := MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:     5,
		DiscNumber: 5,
		PlayAllNum: 4,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(titles, order, 4, ch, BuildOptions{
		Label:         "THE_OFFICE",
		FallbackMedia: "The Office",
		Season:        5,
		DiscNumber:    5,
		CatalogSource: "live",
	})
	byNum := make(map[int]model.Suggestion)
	for _, s := range sugs {
		byNum[s.Title.Number] = s
	}
	wantEps := map[int]struct{ ep, title string }{
		1: {"23", "Broke"},
		2: {"24", "Casual Friday"},
		3: {"25", "Cafe Disco"},
		6: {"26", "Company Picnic"},
	}
	for num, want := range wantEps {
		s := byNum[num]
		if s.Episode != want.ep || s.EpisodeTitle != want.title {
			t.Fatalf("T%d: got S%sE%s %q, want E%s %q", num, s.Season, s.Episode, s.EpisodeTitle, want.ep, want.title)
		}
		if s.Confidence != "possible" || s.Selected {
			t.Fatalf("T%d: expected possible + unselected without outputDir proof, got conf=%q sel=%v", num, s.Confidence, s.Selected)
		}
		if s.PlayAllCount != 4 || s.PlayAllIndex == 0 {
			t.Fatalf("T%d: expected PlayAll index/count metadata, got %d/%d", num, s.PlayAllIndex, s.PlayAllCount)
		}
	}
	if byNum[17].EpisodeTitle != "Gag Reel" || byNum[17].Selected {
		t.Fatalf("expected T17 labeled as Gag Reel extra (unselected), got %+v", byNum[17])
	}
	if byNum[30].EpisodeTitle != "Webisodes" {
		t.Fatalf("expected T30 labeled as Webisodes extra, got %+v", byNum[30])
	}

	// 2. With S05e01..S05e22 already in outputDir: E23..E26 is the ONLY unripped runtime-verified window -> likely + auto-selected!
	outDir := t.TempDir()
	s5Dir := filepath.Join(outDir, "The Office", "Season 05")
	if err := os.MkdirAll(s5Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		"The Office - S05e16 - Blood Drive.mkv",
		"The Office - S05e17 - Golden Ticket.mkv",
		"The Office - S05e21 - Michael Scott Paper Company.mkv",
		"The Office - S05e22 - Heavy Competition.mkv",
	} {
		if err := os.WriteFile(filepath.Join(s5Dir, f), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	existing := ScanExistingEpisodes(outDir, "The Office", 5)
	if !existing[16] || !existing[22] || existing[23] {
		t.Fatalf("unexpected ScanExistingEpisodes result: %+v", existing)
	}
	ch2 := MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:           5,
		DiscNumber:       5,
		PlayAllNum:       4,
		NativeDVD:        true,
		ExistingEpisodes: existing,
	})
	sugs2 := BuildSuggestionsWithOptions(titles, order, 4, ch2, BuildOptions{
		Label:            "THE_OFFICE",
		FallbackMedia:    "The Office",
		OutputDir:        outDir,
		Season:           5,
		DiscNumber:       5,
		CatalogSource:    "live",
		ExistingEpisodes: existing,
	})
	for _, s := range sugs2 {
		if want, ok := wantEps[s.Title.Number]; ok {
			if s.Episode != want.ep || !s.Selected || s.Confidence != "likely" {
				t.Fatalf("T%d: expected likely + Selected for unique unripped window, got ep=%q conf=%q sel=%v", s.Title.Number, s.Episode, s.Confidence, s.Selected)
			}
		}
	}
}

func TestFlatRuntimeNextAfterDoesNotAutoSelectWhenMultipleUnrippedRemain(t *testing.T) {
	nodes := officeSeason5Nodes()
	// Play All 4 flat episodes without extras; only E16..E19 ripped so E21-24, E22-25, E23-26 all remain unripped.
	titles := []model.Title{
		{Number: 1, Seconds: 1298, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1298, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1298, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1298, Chapters: 5, Source: "04"},
	}
	existing := map[int]bool{16: true, 17: true, 18: true, 19: true, 20: true}
	ch := MatchCatalogWithOptions(nodes, titles, titles, MatchOptions{
		Season:           5,
		DiscNumber:       4,
		NativeDVD:        true,
		ExistingEpisodes: existing,
	})
	sugs := BuildSuggestionsWithOptions(titles, titles, 0, ch, BuildOptions{
		Label:            "THE_OFFICE",
		FallbackMedia:    "The Office",
		Season:           5,
		DiscNumber:       4,
		ExistingEpisodes: existing,
	})
	if sugs[0].Episode != "21" || sugs[0].Selected || sugs[0].Confidence != "possible" {
		t.Fatalf("expected nextAfter E21 suggested as possible + unselected, got %+v", sugs[0])
	}
}

func TestFlatRuntimeAmbiguousWhenNoDisambiguatingSignals(t *testing.T) {
	nodes := officeSeason5Nodes()
	titles := []model.Title{
		{Number: 1, Seconds: 1298, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1298, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1299, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1298, Chapters: 5, Source: "04"},
	}
	ch := MatchCatalogWithOptions(nodes, titles, titles, MatchOptions{
		Season:     5,
		DiscNumber: 3,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(titles, titles, 0, ch, BuildOptions{
		Label:         "THE_OFFICE",
		FallbackMedia: "The Office",
		Season:        5,
		DiscNumber:    3,
	})
	for _, s := range sugs {
		if s.Confidence != "ambiguous" || s.Selected || s.Media != "The Office" || s.Season != "5" {
			t.Fatalf("expected ambiguous unselected suggestion with canonical show/season, got %+v", s)
		}
	}
}

func TestNativeDVDSourceFileMatching(t *testing.T) {
	nodes := []MediaNode{{
		Title: "The Office",
		Year:  2005,
		Releases: []ReleaseNode{{
			Title: "Season Two DVD",
			Discs: []DiscNode{
				{
					Name: "Disc One",
					Titles: []EntryNode{
						{SourceFile: "01", Duration: "0:20:50", Size: 904900608, Item: &ItemNode{Type: "Episode", Title: "The Dundies", Season: "2", Episode: "1"}},
						{SourceFile: "02", Duration: "0:21:31", Size: 936390656, Item: &ItemNode{Type: "Episode", Title: "Sexual Harassment", Season: "2", Episode: "2"}},
						{SourceFile: "06", Duration: "0:21:28", Size: 898885632, Item: &ItemNode{Type: "Episode", Title: "Office Olympics", Season: "2", Episode: "3"}},
						{SourceFile: "11", Duration: "0:09:35", Size: 382451712, Item: &ItemNode{Type: "DeletedScene", Title: "The Dundies", Season: "2", Episode: "1"}},
					},
				},
				{
					Name: "Disc Two",
					Titles: []EntryNode{
						{SourceFile: "01", Duration: "0:21:32", Size: 935524352, Item: &ItemNode{Type: "Episode", Title: "The Client", Season: "2", Episode: "7"}},
						{SourceFile: "02", Duration: "0:21:31", Size: 938610688, Item: &ItemNode{Type: "Episode", Title: "Performance Review", Season: "2", Episode: "8"}},
						{SourceFile: "06", Duration: "0:22:03", Size: 926011392, Item: &ItemNode{Type: "Episode", Title: "Email Surveillance", Season: "2", Episode: "9"}},
					},
				},
			},
		}},
	}}
	// Native DVD scan has Size == 0 and GlobalDiscID == "" (and equal/close episode runtimes 21:31 / 21:28).
	scan := []model.Title{
		{Number: 1, Seconds: 1250, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1291, Chapters: 5, Source: "02"},
		{Number: 6, Seconds: 1288, Chapters: 5, Source: "06"},
		{Number: 11, Seconds: 575, Chapters: 2, Source: "11"},
	}
	ch := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{
		Season:     2,
		DiscNumber: 1,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(scan, nil, 0, ch, BuildOptions{
		Label:         "THE_OFFICE_S2_D1",
		FallbackMedia: "The Office",
		Season:        2,
		DiscNumber:    1,
	})
	if len(sugs) != 4 {
		t.Fatalf("expected 4 suggestions, got %d", len(sugs))
	}
	for i, want := range []string{"The Dundies", "Sexual Harassment", "Office Olympics"} {
		if sugs[i].EpisodeTitle != want || !sugs[i].Selected || sugs[i].Confidence != "catalog" {
			t.Fatalf("row %d: expected catalog Selected %q, got %+v", i, want, sugs[i])
		}
	}
	if sugs[3].Kind != "DeletedScene" || sugs[3].Selected {
		t.Fatalf("expected T11 DeletedScene unselected, got %+v", sugs[3])
	}
}

func TestZeroDBPlayAllAndEpisodeClusterHeuristics(t *testing.T) {
	// 1. Play All with zero catalog data + existing episodes S02e01..S02e04 -> suggests episodes 5..7 (unselected).
	playAllTitles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1315, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1318, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 3953, Chapters: 15, Source: "04"},
		{Number: 5, Seconds: 540, Chapters: 2, Source: "05"},
	}
	order := playAllTitles[:3]
	sugs := BuildSuggestionsWithOptions(playAllTitles, order, 4, make(Choices), BuildOptions{
		Label:            "MY_SHOW_S2_D2",
		FallbackMedia:    "MY SHOW",
		Season:           2,
		DiscNumber:       2,
		ExistingEpisodes: map[int]bool{1: true, 2: true, 3: true, 4: true},
	})
	for i := 0; i < 3; i++ {
		if sugs[i].PlayAllIndex != i+1 || sugs[i].PlayAllCount != 3 {
			t.Fatalf("row %d: expected PlayAll %d/3, got %d/%d", i, i+1, sugs[i].PlayAllIndex, sugs[i].PlayAllCount)
		}
		if sugs[i].Selected || sugs[i].Kind != "Episode" || sugs[i].Season != "2" {
			t.Fatalf("row %d: unexpected zero-DB PlayAll row %+v", i, sugs[i])
		}
	}
	if sugs[0].Episode != "5" || sugs[1].Episode != "6" || sugs[2].Episode != "7" {
		t.Fatalf("expected sequential episodes 5,6,7, got %q,%q,%q", sugs[0].Episode, sugs[1].Episode, sugs[2].Episode)
	}

	// 2. Non-Play-All disc with zero catalog data -> multi-chapter episode cluster gets EpisodeHint.
	blurayTitles := []model.Title{
		{Number: 0, Seconds: 1320, Chapters: 6, Source: "00010.mpls"},
		{Number: 1, Seconds: 1340, Chapters: 6, Source: "00011.mpls"},
		{Number: 2, Seconds: 1310, Chapters: 6, Source: "00012.mpls"},
		{Number: 3, Seconds: 900, Chapters: 2, Source: "00050.mpls"},
		{Number: 4, Seconds: 120, Chapters: 1, Source: "00099.m2ts"},
	}
	sugs2 := BuildSuggestionsWithOptions(blurayTitles, nil, 0, make(Choices), BuildOptions{
		Label:         "UNKNOWN_SHOW_S1_D1",
		FallbackMedia: "UNKNOWN SHOW",
		Season:        1,
	})
	for i := 0; i < 3; i++ {
		if !sugs2[i].EpisodeHint || sugs2[i].Selected {
			t.Fatalf("title %d: expected EpisodeHint=true Selected=false, got %+v", i, sugs2[i])
		}
	}
	if sugs2[3].EpisodeHint {
		t.Fatalf("2-chapter extra should not get EpisodeHint: %+v", sugs2[3])
	}
}

func TestExtractSeasonEpisodesDeprioritizesExtendedAndMarksExisting(t *testing.T) {
	nodes := officeSeason5Nodes()
	outDir := t.TempDir()
	s5Dir := filepath.Join(outDir, "The Office", "Season 05")
	if err := os.MkdirAll(s5Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s5Dir, "The Office - S05e23 - Broke.mkv"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	media, eps := ExtractSeasonEpisodes(nodes, 5, outDir)
	if media != "The Office" {
		t.Fatalf("expected canonical media 'The Office', got %q", media)
	}
	if len(eps) != 11 {
		t.Fatalf("expected 11 standard episodes (not 1-ep Superfan release), got %d: %+v", len(eps), eps)
	}
	foundBroke := false
	for _, ep := range eps {
		if ep.Episode == "23" {
			foundBroke = true
			if !ep.Exists || ep.Seconds != 1298 {
				t.Fatalf("expected S05E23 Broke existing with standard runtime 1298s, got %+v", ep)
			}
		}
	}
	if !foundBroke {
		t.Fatal("missing S05E23 Broke from SeasonEpisodes")
	}
}

func TestScanExistingEpisodesRejectsSymlinksEscapingOutputDir(t *testing.T) {
	outside := t.TempDir()
	outsideSeason := filepath.Join(outside, "Season 05")
	if err := os.MkdirAll(outsideSeason, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideSeason, "The Office - S05e23 - Broke.mkv"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Media directory is a symlink pointing outside outputDir.
	outDir1 := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(outDir1, "The Office")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got := ScanExistingEpisodes(outDir1, "The Office", 5); len(got) != 0 {
		t.Fatalf("expected symlinked media directory outside outputDir to be rejected, got %+v", got)
	}

	// 2. Season directory is a symlink pointing outside outputDir.
	outDir2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outDir2, "The Office"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSeason, filepath.Join(outDir2, "The Office", "Season 05")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if got := ScanExistingEpisodes(outDir2, "The Office", 5); len(got) != 0 {
		t.Fatalf("expected symlinked season directory outside outputDir to be rejected, got %+v", got)
	}
}

func TestFlatRuntimeConflictingExtrasAndExistingEpisodesNeverAutoSelectsWrongDisc(t *testing.T) {
	nodes := officeSeason5Nodes()
	titles := []model.Title{
		{Number: 1, Seconds: 1300, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1299, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1300, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 5193, Chapters: 17, Source: "04"},
		{Number: 6, Seconds: 1298, Chapters: 5, Source: "06"},
		{Number: 17, Seconds: 889, Chapters: 2, Source: "17"},
		{Number: 18, Seconds: 526, Chapters: 2, Source: "18"},
		{Number: 19, Seconds: 1801, Chapters: 2, Source: "19"},
		{Number: 22, Seconds: 152, Chapters: 3, Source: "22"},
		{Number: 30, Seconds: 1218, Chapters: 3, Source: "30"},
	}
	order := []model.Title{titles[0], titles[1], titles[2], titles[4]}

	// Only E23 already exists in outputDir -> E16-19 is the sole completely unripped window in the season,
	// contradicting all 5 extras matching Disc 4 (E20-26). Include a second copy of the release WITHOUT
	// extras to verify cross-release reconciliation prevents the extras-free release from auto-selecting E16-19!
	relNoExtras := ReleaseNode{
		Title: "2020 Complete Series Blu-ray (No Extras Copy)",
		Discs: []DiscNode{
			nodes[0].Releases[0].Discs[0],
			{
				Name:   "Season Five Disc Four",
				Titles: nodes[0].Releases[0].Discs[1].Titles[:7], // episodes only, no extras
			},
		},
	}
	relOnlyDisc3 := ReleaseNode{
		Title: "Partial Community Upload (Only Disc 3)",
		Discs: []DiscNode{nodes[0].Releases[0].Discs[0]},
	}
	nodes[0].Releases = append(nodes[0].Releases, relNoExtras, relOnlyDisc3)

	existing := map[int]bool{23: true}
	ch := MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:           5,
		DiscNumber:       5,
		PlayAllNum:       4,
		NativeDVD:        true,
		ExistingEpisodes: existing,
	})
	sugs := BuildSuggestionsWithOptions(titles, order, 4, ch, BuildOptions{
		Label:            "THE_OFFICE",
		FallbackMedia:    "The Office",
		Season:           5,
		DiscNumber:       5,
		CatalogSource:    "live",
		ExistingEpisodes: existing,
	})
	for _, s := range sugs {
		if s.Title.Number == 1 || s.Title.Number == 2 || s.Title.Number == 3 || s.Title.Number == 6 {
			if s.Selected {
				t.Fatalf("T%d must NOT be auto-selected under conflicting extras vs existing episodes: %+v", s.Title.Number, s)
			}
			if s.Episode == "16" || s.Episode == "17" || s.Episode == "18" || s.Episode == "19" {
				t.Fatalf("T%d misassigned to Disc 3 E%s despite 5 Disc-4 extras: %+v", s.Title.Number, s.Episode, s)
			}
		}
	}
}

func TestFlatRuntimeRejectsNonConsecutiveEpisodeGaps(t *testing.T) {
	// Catalog only has E01 and E03 (E02 missing) with equal runtimes; must NOT match as a contiguous 2-ep sequence.
	nodes := []MediaNode{{
		Title: "Gap Show",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "One", Season: "1", Episode: "1"}},
					{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Three", Season: "1", Episode: "3"}},
				},
			}},
		}},
	}}
	scan := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1320, Chapters: 5, Source: "02"},
	}
	ch := MatchCatalogWithOptions(nodes, scan, scan, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true})
	if len(ch) != 0 {
		t.Fatalf("expected no match across E01->E03 gap, got %+v", ch)
	}

	// Range continuity (E1-2 followed by E3) IS valid.
	rangeNodes := []MediaNode{{
		Title: "Range Show",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Double Premiere", Season: "1", Episode: "1-2"}},
					{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Episode Three", Season: "1", Episode: "3"}},
				},
			}},
		}},
	}}
	rangeScan := []model.Title{
		{Number: 1, Seconds: 2520, Chapters: 8, Source: "01"},
		{Number: 2, Seconds: 1320, Chapters: 5, Source: "02"},
	}
	ch2 := MatchCatalogWithOptions(rangeNodes, rangeScan, rangeScan, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true})
	if len(ch2) != 2 {
		t.Fatalf("expected continuous E1-2 -> E3 sequence to match, got %+v", ch2)
	}
}

func TestNativeDVDSourceMatchingRejectsIncompleteDiscCatalog(t *testing.T) {
	// 3 episodes on catalog DVD disc, but 3rd episode is missing duration -> must NOT qualify for RankDVDSource.
	nodes := []MediaNode{{
		Title: "Partial DVD",
		Releases: []ReleaseNode{{
			Title: "Season 1 DVD",
			Discs: []DiscNode{{
				Name: "Disc One",
				Titles: []EntryNode{
					{SourceFile: "01", Duration: "0:21:00", Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "1", Episode: "1"}},
					{SourceFile: "02", Duration: "0:21:00", Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "1", Episode: "2"}},
					{SourceFile: "03", Duration: "", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"}},
				},
			}},
		}},
	}}
	scan := []model.Title{
		{Number: 1, Seconds: 1260, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1260, Chapters: 5, Source: "02"},
	}
	ch := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true})
	if len(ch) != 0 {
		t.Fatalf("expected incomplete DVD catalog disc to be withheld from RankDVDSource, got %+v", ch)
	}

	// 3rd episode has empty title -> must also be withheld from RankDVDSource!
	nodes[0].Releases[0].Discs[0].Titles[2] = EntryNode{
		SourceFile: "03", Duration: "0:21:00", Item: &ItemNode{Type: "Episode", Title: "", Season: "1", Episode: "3"},
	}
	ch2 := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true})
	if len(ch2) != 0 {
		t.Fatalf("expected untitled episode on DVD catalog disc to withhold RankDVDSource, got %+v", ch2)
	}

	// 3rd episode has empty title AND empty season -> must still withhold RankDVDSource!
	nodes[0].Releases[0].Discs[0].Titles[2] = EntryNode{
		SourceFile: "03", Duration: "0:21:00", Item: &ItemNode{Type: "Episode", Title: "", Season: "", Episode: "3"},
	}
	ch3 := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true})
	if len(ch3) != 0 {
		t.Fatalf("expected untitled seasonless episode on DVD catalog disc to withhold RankDVDSource, got %+v", ch3)
	}
}

func TestExactSourceAndSizeRejectsInvalidEpisodeSpans(t *testing.T) {
	nodes := []MediaNode{{
		Title: "Invalid Exact Ep",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{SourceFile: "00001.mpls", Duration: "0:21:00", Size: 5000, Item: &ItemNode{Type: "Episode", Title: "Too High", Season: "1", Episode: "10000"}},
					{SourceFile: "00002.mpls", Duration: "0:21:00", Size: 5001, Item: &ItemNode{Type: "Episode", Title: "Wide Span", Season: "1", Episode: "1-25"}},
					{SourceFile: "00003.mpls", Duration: "0:21:00", Size: 5002, Item: &ItemNode{Type: "Episode", Title: "Empty Ep", Season: "1", Episode: ""}},
				},
			}},
		}},
	}}
	scan := []model.Title{
		{Number: 1, Seconds: 1260, Source: "00001.mpls", Size: 5000},
		{Number: 2, Seconds: 1260, Source: "00002.mpls", Size: 5001},
		{Number: 3, Seconds: 1260, Source: "00003.mpls", Size: 5002},
	}
	if ch := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{Season: 1}); len(ch) != 0 {
		t.Fatalf("expected invalid episode spans to be rejected from exact matching, got %+v", ch)
	}
}

func TestReinsertingDisc1AndLibraryOnlyGapNeverAutoSelectWrongEpisodes(t *testing.T) {
	// Flat-runtime 8-episode season (E01..E08 all 21:38), E01..E04 already ripped.
	var entries []EntryNode
	for ep := 1; ep <= 8; ep++ {
		entries = append(entries, EntryNode{
			Duration: "0:21:38",
			Item:     &ItemNode{Type: "Episode", Title: "Episode", Season: "1", Episode: string(rune('0' + ep))},
		})
	}
	nodes := []MediaNode{{
		Title:    "Flat Eight",
		Releases: []ReleaseNode{{Discs: []DiscNode{{Name: "Disc 1", Titles: entries[:4]}, {Name: "Disc 2", Titles: entries[4:]}}}},
	}}
	outDir := t.TempDir()
	s1Dir := filepath.Join(outDir, "Flat Eight", "Season 01")
	if err := os.MkdirAll(s1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		"Flat Eight - S01e01 - Episode.mkv",
		"Flat Eight - S01e02 - Episode.mkv",
		"Flat Eight - S01e03 - Episode.mkv",
		"Flat Eight - S01e04 - Episode.mkv",
	} {
		if err := os.WriteFile(filepath.Join(s1Dir, f), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	existing := ScanExistingEpisodes(outDir, "Flat Eight", 1)
	titles := []model.Title{
		{Number: 1, Seconds: 1298, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1298, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1298, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1298, Chapters: 5, Source: "04"},
	}

	// Case 1: Reinserting Disc 1 (DiscNumber: 1) -> must map to E01-E04 (marked existing, NOT selected, NOT E05-E08!).
	ch1 := MatchCatalogWithOptions(nodes, titles, titles, MatchOptions{
		Season:           1,
		DiscNumber:       1,
		NativeDVD:        true,
		ExistingEpisodes: existing,
	})
	sugs1 := BuildSuggestionsWithOptions(titles, titles, 0, ch1, BuildOptions{
		Label:            "FLAT_EIGHT_S1_D1",
		FallbackMedia:    "Flat Eight",
		OutputDir:        outDir,
		Season:           1,
		DiscNumber:       1,
		ExistingEpisodes: existing,
	})
	for i, s := range sugs1 {
		wantEp := string(rune('1' + i))
		if s.Episode != wantEp || !s.Exists || s.Selected {
			t.Fatalf("Disc 1 reinsert row %d: expected existing unselected E%s, got ep=%q exists=%v sel=%v", i, wantEp, s.Episode, s.Exists, s.Selected)
		}
	}

	// Case 2: No DiscNumber and no disc extras -> library-only gap suggests E05-E08 as possible (UNSELECTED!).
	ch2 := MatchCatalogWithOptions(nodes, titles, titles, MatchOptions{
		Season:           1,
		DiscNumber:       0,
		NativeDVD:        true,
		ExistingEpisodes: existing,
	})
	sugs2 := BuildSuggestionsWithOptions(titles, titles, 0, ch2, BuildOptions{
		Label:            "FLAT_EIGHT_S1",
		FallbackMedia:    "Flat Eight",
		OutputDir:        outDir,
		Season:           1,
		ExistingEpisodes: existing,
	})
	for i, s := range sugs2 {
		if s.Selected || s.Confidence != "possible" {
			t.Fatalf("library-only gap row %d must stay possible+unselected without inserted-disc corroboration, got %+v", i, s)
		}
	}
}

func TestNativeDVDOverlappingDiscCandidatesNeverAutoSelectMixedTitles(t *testing.T) {
	makeOverlapNodes := func(d1, d2, d3 string) []MediaNode {
		return []MediaNode{{
			Title: "Overlap Show",
			Releases: []ReleaseNode{{
				Title: "Season 1 DVD",
				Discs: []DiscNode{
					{
						Name: "Disc A",
						Titles: []EntryNode{
							{SourceFile: "01", Duration: d1, Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "1", Episode: "1"}},
							{SourceFile: "02", Duration: d2, Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "1", Episode: "2"}},
						},
					},
					{
						Name: "Disc B",
						Titles: []EntryNode{
							{SourceFile: "02", Duration: d2, Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"}},
							{SourceFile: "03", Duration: d3, Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "1", Episode: "4"}},
						},
					},
				},
			}},
		}}
	}

	// 1. Equal runtimes across overlapping discs (01/02 vs 02/03).
	equalScan := []model.Title{
		{Number: 1, Seconds: 1260, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1260, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1260, Chapters: 5, Source: "03"},
	}
	ch := MatchCatalogWithOptions(makeOverlapNodes("0:21:00", "0:21:00", "0:21:00"), equalScan, nil, MatchOptions{Season: 1, NativeDVD: true})
	sugs := BuildSuggestionsWithOptions(equalScan, nil, 0, ch, BuildOptions{
		Label:         "OVERLAP_SHOW_S1",
		FallbackMedia: "Overlap Show",
		Season:        1,
	})
	for _, s := range sugs {
		if s.Selected {
			t.Fatalf("title #%d must NOT be auto-selected when two equal-ranked DVD discs overlap: %+v", s.Title.Number, s)
		}
	}

	// 2. Distinct runtimes plus extra non-overlapping titles (04 at 20:50, 05 at 22:10):
	// the whole-disc tie must prevent matchDiscRuntimes from auto-selecting ANY title on the scan.
	distinctScan := []model.Title{
		{Number: 1, Seconds: 1250, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1290, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1330, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1250, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1330, Chapters: 5, Source: "05"},
	}
	ch2 := MatchCatalogWithOptions(makeOverlapNodes("0:20:50", "0:21:30", "0:22:10"), distinctScan, nil, MatchOptions{Season: 1, NativeDVD: true})
	sugs2 := BuildSuggestionsWithOptions(distinctScan, nil, 0, ch2, BuildOptions{
		Label:         "OVERLAP_SHOW_S1",
		FallbackMedia: "Overlap Show",
		Season:        1,
	})
	for _, s := range sugs2 {
		if s.Selected {
			t.Fatalf("distinct-runtime overlap title #%d must NOT be auto-selected: %+v", s.Title.Number, s)
		}
	}

	// 3. Native DVD tie with Play All order on extra titles 04/05 at 21:30/21:30 must NOT
	// let matchFlatPlayAll promote the cross-disc E2-E3 window to RankFlatLikely.
	playAllScan := []model.Title{
		{Number: 1, Seconds: 1250, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1290, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1330, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1290, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1290, Chapters: 5, Source: "05"},
	}
	playAllOrder := []model.Title{playAllScan[3], playAllScan[4]}
	ch3 := MatchCatalogWithOptions(makeOverlapNodes("0:20:50", "0:21:30", "0:22:10"), playAllScan, playAllOrder, MatchOptions{Season: 1, NativeDVD: true})
	sugs3 := BuildSuggestionsWithOptions(playAllScan, playAllOrder, 0, ch3, BuildOptions{
		Label:         "OVERLAP_SHOW_S1",
		FallbackMedia: "Overlap Show",
		Season:        1,
	})
	for _, s := range sugs3 {
		if s.Selected {
			t.Fatalf("Play All title #%d must NOT be auto-selected after native DVD tie: %+v", s.Title.Number, s)
		}
	}
}

func TestNativeDVDSpecialsExactSourceMatchBeatsRegularBluRayRuntime(t *testing.T) {
	// Unknown-season Season 00 specials DVD with matching (SourceFile, Duration) alongside a
	// regular-season Blu-ray release sharing the same two distinct runtimes: native DVD exact
	// whole-disc matching must win and select Season 00 specials (not the Blu-ray runtime guess).
	nodes := []MediaNode{{
		Title: "Specials Show",
		Releases: []ReleaseNode{
			{
				Title: "Specials DVD",
				Discs: []DiscNode{{
					Name: "Specials Disc",
					Titles: []EntryNode{
						{SourceFile: "01", Duration: "0:45:00", Item: &ItemNode{Type: "Episode", Title: "Christmas Special", Season: "00", Episode: "1"}},
						{SourceFile: "02", Duration: "0:50:00", Item: &ItemNode{Type: "Episode", Title: "New Year Special", Season: "00", Episode: "2"}},
					},
				}},
			},
			{
				Title: "Season 1 Blu-ray",
				Discs: []DiscNode{{
					Name: "Disc 1",
					Titles: []EntryNode{
						{SourceFile: "00001.mpls", Duration: "0:45:00", Item: &ItemNode{Type: "Episode", Title: "Regular Ep 1", Season: "1", Episode: "1"}},
						{SourceFile: "00002.mpls", Duration: "0:50:00", Item: &ItemNode{Type: "Episode", Title: "Regular Ep 2", Season: "1", Episode: "2"}},
					},
				}},
			},
		},
	}}
	scan := []model.Title{
		{Number: 1, Seconds: 2700, Chapters: 8, Source: "01"},
		{Number: 2, Seconds: 3000, Chapters: 8, Source: "02"},
	}
	ch := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{Season: 0, NativeDVD: true})
	sugs := BuildSuggestionsWithOptions(scan, nil, 0, ch, BuildOptions{
		Label:         "SPECIALS_SHOW",
		FallbackMedia: "Specials Show",
	})
	if len(sugs) != 2 || !sugs[0].Selected || !sugs[1].Selected {
		t.Fatalf("expected both Season 00 specials selected via native DVD source match, got %+v", sugs)
	}
	if sugs[0].PlexPath != "Specials Show/Season 00/Specials Show - S00e01 - Christmas Special.mkv" ||
		sugs[1].PlexPath != "Specials Show/Season 00/Specials Show - S00e02 - New Year Special.mkv" {
		t.Fatalf("expected Season 00 paths, got %q and %q", sugs[0].PlexPath, sugs[1].PlexPath)
	}
}

func TestUnknownSeasonNeverAutoSelectsSeasonZeroSpecialsByRuntime(t *testing.T) {
	// Regular Season 1 has 4 flat episodes (ambiguous for a 2-title Play All disc),
	// while Season 00 specials has 2 episodes with the same runtime. Must NOT auto-select Season 00!
	nodes := []MediaNode{{
		Title: "Show With Specials",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{
				{
					Name: "Season 1 Disc",
					Titles: []EntryNode{
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Reg 1", Season: "1", Episode: "1"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Reg 2", Season: "1", Episode: "2"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Reg 3", Season: "1", Episode: "3"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Reg 4", Season: "1", Episode: "4"}},
					},
				},
				{
					Name: "Specials Disc",
					Titles: []EntryNode{
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Special 1", Season: "0", Episode: "1"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Special 2", Season: "0", Episode: "2"}},
					},
				},
			},
		}},
	}}
	scan := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1320, Chapters: 5, Source: "02"},
	}
	ch := MatchCatalogWithOptions(nodes, scan, scan, MatchOptions{Season: 0, NativeDVD: true})
	sugs := BuildSuggestionsWithOptions(scan, scan, 0, ch, BuildOptions{
		Label:         "SHOW_WITH_SPECIALS",
		FallbackMedia: "Show With Specials",
	})
	for _, s := range sugs {
		if s.Selected || s.Season == "0" || s.Season == "00" {
			t.Fatalf("unknown-season disc must NOT auto-select Season 00 specials by runtime: %+v", s)
		}
	}
}

func TestExactCatalogMatchPreservesSeasonZeroSpecials(t *testing.T) {
	nodes := []MediaNode{{
		Title: "Specials Show",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				GlobalDiscID: "1111111111111111111111111111111111111111",
				Titles: []EntryNode{
					{SourceFile: "00001.mpls", Duration: "0:45:00", Size: 9000000000, Item: &ItemNode{Type: "Episode", Title: "Christmas Special", Season: "00", Episode: "1"}},
				},
			}},
		}},
	}}
	scan := []model.Title{
		{Number: 1, Seconds: 2700, Chapters: 8, Source: "00001.mpls", Size: 9000000000},
	}
	ch := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{
		GlobalDiscID: "1111111111111111111111111111111111111111",
	})
	sugs := BuildSuggestionsWithOptions(scan, nil, 0, ch, BuildOptions{
		Label:         "SPECIALS_SHOW",
		FallbackMedia: "Specials Show",
	})
	if len(sugs) != 1 || !sugs[0].Selected || sugs[0].Confidence != "catalog" || sugs[0].PlexPath != "Specials Show/Season 00/Specials Show - S00e01 - Christmas Special.mkv" {
		t.Fatalf("expected Season 00 exact catalog match preserved, got %+v", sugs)
	}
}

func TestExtractSeasonEpisodesCombinedRangeRequiresFullSpanCoverage(t *testing.T) {
	nodes := []MediaNode{{
		Title: "Range Show",
		Releases: []ReleaseNode{{
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
				},
			}},
		}},
	}}
	outDir := t.TempDir()
	s1Dir := filepath.Join(outDir, "Range Show", "Season 01")
	if err := os.MkdirAll(s1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Only E01 exists -> combined E01-E02 must NOT be marked Exists=true!
	if err := os.WriteFile(filepath.Join(s1Dir, "Range Show - S01e01 - Part 1.mkv"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, eps := ExtractSeasonEpisodes(nodes, 1, outDir)
	if len(eps) != 1 || eps[0].Exists {
		t.Fatalf("expected E01-E02 Exists=false when only E01 is on disk, got %+v", eps)
	}
	// Once E02 also exists -> full span covered, Exists=true.
	if err := os.WriteFile(filepath.Join(s1Dir, "Range Show - S01e02 - Part 2.mkv"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, eps2 := ExtractSeasonEpisodes(nodes, 1, outDir)
	if len(eps2) != 1 || !eps2[0].Exists {
		t.Fatalf("expected E01-E02 Exists=true once both E01 and E02 are on disk, got %+v", eps2)
	}
}

func TestParseEpisodeSpanBoundsAndPickerSkipsInvalidDurations(t *testing.T) {
	for _, bad := range []string{"", "0", "-1", "10000", "1-10000", "1-999999999", "1-25", "5-3", "abc"} {
		if s, e, ok := parseEpisodeSpan(bad); ok {
			t.Errorf("parseEpisodeSpan(%q) = (%d, %d, true), want rejected", bad, s, e)
		}
	}
	if s, e, ok := parseEpisodeSpan("1-2"); !ok || s != 1 || e != 2 {
		t.Errorf("parseEpisodeSpan(\"1-2\") = (%d, %d, %v), want (1, 2, true)", s, e, ok)
	}
	if s, e, ok := parseEpisodeSpan("9999"); !ok || s != 9999 || e != 9999 {
		t.Errorf("parseEpisodeSpan(\"9999\") = (%d, %d, %v), want (9999, 9999, true)", s, e, ok)
	}

	// Primary release has invalid/zero durations; fallback TVMaze release has valid metadata-only entries.
	// ExtractSeasonEpisodes must skip invalid primary entries so TVMaze wins the picker.
	nodes := []MediaNode{
		{
			Title: "Broken Show",
			Releases: []ReleaseNode{{
				Title: "Broken Primary",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Duration: "0:00:00", Item: &ItemNode{Type: "Episode", Title: "Bad Zero", Season: "1", Episode: "1"}},
						{Duration: "invalid", Item: &ItemNode{Type: "Episode", Title: "Bad Parse", Season: "1", Episode: "2"}},
					},
				}},
			}},
		},
		{
			Title: "Broken Show",
			Releases: []ReleaseNode{{
				Title: "TVMaze Episode Guide",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Duration: "", Item: &ItemNode{Type: "Episode", Title: "Good One", Season: "1", Episode: "1"}},
						{Duration: "", Item: &ItemNode{Type: "Episode", Title: "Good Two", Season: "1", Episode: "2"}},
					},
				}},
			}},
		},
	}
	if HasSeasonEpisodes(nodes[:1], 1) {
		t.Fatal("expected HasSeasonEpisodes to reject zero/invalid durations")
	}
	_, eps := ExtractSeasonEpisodes(nodes, 1, "")
	if len(eps) != 2 || eps[0].Title != "Good One" || eps[1].Title != "Good Two" {
		t.Fatalf("expected valid TVMaze entries to win picker over invalid durations, got %+v", eps)
	}
}

func TestDisc1NeverIncrementsPastExistingEpisodesInZeroDBOrFlatFallback(t *testing.T) {
	// 1. Zero-DB Play All Disc 1 with 6 episodes where E01..E03 and E05..E06 already exist on disk
	// (e.g. E04 failed on an earlier rip): must stay anchored at E01..E06, NOT jump to E07..E12!
	var titles []model.Title
	for i := 1; i <= 6; i++ {
		titles = append(titles, model.Title{Number: i, Seconds: 1320, Chapters: 5, Source: "0" + string(rune('0'+i))})
	}
	titles = append(titles, model.Title{Number: 7, Seconds: 7920, Chapters: 30, Source: "07"})
	order := titles[:6]

	existing := map[int]bool{1: true, 2: true, 3: true, 5: true, 6: true}
	sugs := BuildSuggestionsWithOptions(titles, order, 7, make(Choices), BuildOptions{
		Label:            "SIX_EP_SHOW_S1_D1",
		FallbackMedia:    "Six Ep Show",
		Season:           1,
		DiscNumber:       1,
		ExistingEpisodes: existing,
	})
	for i := 0; i < 6; i++ {
		wantEp := string(rune('1' + i))
		if sugs[i].Episode != wantEp {
			t.Fatalf("zero-DB Disc 1 row %d: got episode %q, want %q", i, sugs[i].Episode, wantEp)
		}
		wantExists := (i + 1) != 4
		if sugs[i].Exists != wantExists {
			t.Fatalf("zero-DB Disc 1 row %d (ep %s): Exists=%v, want %v", i, wantEp, sugs[i].Exists, wantExists)
		}
	}

	// 2. Flat-runtime catalog missing Episode 1 (only has E07..E18) with DiscNumber=1 and
	// E01..E06 already on disk: Disc 1 must NOT fall through to ExistingEpisodes and map onto E07..E12!
	var entries []EntryNode
	for ep := 7; ep <= 18; ep++ {
		entries = append(entries, EntryNode{
			Duration: "0:22:00",
			Item:     &ItemNode{Type: "Episode", Title: "Ep", Season: "1", Episode: string(rune('0'+ep/10)) + string(rune('0'+ep%10))},
		})
	}
	nodes := []MediaNode{{
		Title:    "Six Ep Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{Name: "Disc 2-3", Titles: entries}}}},
	}}
	ch := MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:           1,
		DiscNumber:       1,
		PlayAllNum:       7,
		NativeDVD:        true,
		ExistingEpisodes: existing,
	})
	sugs2 := BuildSuggestionsWithOptions(titles, order, 7, ch, BuildOptions{
		Label:            "SIX_EP_SHOW_S1_D1",
		FallbackMedia:    "Six Ep Show",
		Season:           1,
		DiscNumber:       1,
		ExistingEpisodes: existing,
	})
	for i := 0; i < 6; i++ {
		if sugs2[i].Episode == "7" || sugs2[i].Episode == "07" || sugs2[i].Episode == "13" {
			t.Fatalf("Disc 1 row %d erroneously jumped to episode %q: %+v", i, sugs2[i].Episode, sugs2[i])
		}
	}

	// 3. Incomplete catalog containing ONLY a single 6-episode window (E07..E12) with matching
	// runtimes: Disc 1 must NOT promote that sole window to RankFlatLikely!
	singleWindowNodes := []MediaNode{{
		Title:    "Six Ep Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{Name: "Disc 2", Titles: entries[:6]}}}},
	}}
	ch3 := MatchCatalogWithOptions(singleWindowNodes, titles, order, MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 7,
		NativeDVD:  true,
	})
	if len(ch3) != 0 {
		t.Fatalf("Disc 1 must not match a sole E07..E12 runtime window, got %+v", ch3)
	}

	// 4. Native DVD catalog disc labeled Disc 2 (E07..E12) with matching numeric SourceFile
	// values: Disc 1 must NOT auto-select E07..E12 via matchDVDSources!
	var dvdSourceEntries []EntryNode
	for i := 0; i < 6; i++ {
		ep := 7 + i
		dvdSourceEntries = append(dvdSourceEntries, EntryNode{
			SourceFile: "0" + string(rune('1'+i)),
			Duration:   "0:22:00",
			Item:       &ItemNode{Type: "Episode", Title: "Ep", Season: "1", Episode: string(rune('0'+ep/10)) + string(rune('0'+ep%10))},
		})
	}
	dvdDisc2Nodes := []MediaNode{{
		Title:    "Six Ep Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{Name: "Disc 2", Titles: dvdSourceEntries}}}},
	}}
	ch4 := MatchCatalogWithOptions(dvdDisc2Nodes, titles, order, MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 7,
		NativeDVD:  true,
	})
	if len(ch4) != 0 {
		t.Fatalf("Disc 1 must not match Disc 2 via native DVD source matching, got %+v", ch4)
	}
	// Even if the catalog disc omits a disc number in its name, Disc 1 must not match E07..E12.
	dvdDisc2Nodes[0].Releases[0].Discs[0].Name = "Season 1"
	ch5 := MatchCatalogWithOptions(dvdDisc2Nodes, titles, order, MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 7,
		NativeDVD:  true,
	})
	if len(ch5) != 0 {
		t.Fatalf("Disc 1 must not match unnamed E07..E12 DVD catalog disc, got %+v", ch5)
	}

	// 5. Distinct runtimes (22:00..22:25 in 5s increments) matching Disc 2 (E07..E12):
	// Disc 1 must NOT match via matchDiscRuntimes or matchRuns!
	distinctTitles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1325, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1330, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1335, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1340, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 1345, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 7995, Chapters: 30, Source: "07"},
	}
	distinctDisc2Nodes := []MediaNode{{
		Title: "Six Ep Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{
			Name: "Disc 2",
			Titles: []EntryNode{
				{SourceFile: "01", Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "1", Episode: "7"}},
				{SourceFile: "02", Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "1", Episode: "8"}},
				{SourceFile: "03", Duration: "0:22:10", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "1", Episode: "9"}},
				{SourceFile: "04", Duration: "0:22:15", Item: &ItemNode{Type: "Episode", Title: "Ep 10", Season: "1", Episode: "10"}},
				{SourceFile: "05", Duration: "0:22:20", Item: &ItemNode{Type: "Episode", Title: "Ep 11", Season: "1", Episode: "11"}},
				{SourceFile: "06", Duration: "0:22:25", Item: &ItemNode{Type: "Episode", Title: "Ep 12", Season: "1", Episode: "12"}},
			},
		}}}},
	}}
	if ch6 := MatchCatalogWithOptions(distinctDisc2Nodes, distinctTitles, distinctTitles[:6], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 7,
		NativeDVD:  true,
	}); len(ch6) != 0 {
		t.Fatalf("Disc 1 must not match Disc 2 via matchDiscRuntimes/matchRuns, got %+v", ch6)
	}

	// 6. Five equal runtimes (22:00) + one 22:05 matching Disc 2 (E07..E12):
	// Disc 1 must NOT match via matchRuns!
	runTitles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1320, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1320, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1320, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1320, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 1325, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 7925, Chapters: 30, Source: "07"},
	}
	runDisc2Nodes := []MediaNode{{
		Title: "Six Ep Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{
			Name: "Disc 2",
			Titles: []EntryNode{
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "1", Episode: "7"}},
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "1", Episode: "8"}},
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "1", Episode: "9"}},
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 10", Season: "1", Episode: "10"}},
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 11", Season: "1", Episode: "11"}},
				{Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Ep 12", Season: "1", Episode: "12"}},
			},
		}}}},
	}}
	if ch7 := MatchCatalogWithOptions(runDisc2Nodes, runTitles, runTitles[:6], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 7,
		NativeDVD:  true,
	}); len(ch7) != 0 {
		t.Fatalf("Disc 1 must not match Disc 2 run via matchRuns, got %+v", ch7)
	}

	// 7. Disc 1 with an extended 1390s premiere and alternating [1325,1320,1325,1320,1325]
	// against catalog [1320,1325,1320,1325,1320,1325]: matchRuns must map titles 2..6 to
	// E02..E06 (position-consistent suffix), NEVER a shifted run (title 6 -> E04).
	extPremiereTitles := []model.Title{
		{Number: 1, Seconds: 1390, Chapters: 6, Source: "01"},
		{Number: 2, Seconds: 1325, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1320, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1325, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1320, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 1325, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 8005, Chapters: 31, Source: "07"},
	}
	extPremiereNodes := []MediaNode{{
		Title: "Six Ep Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{
			Name: "Disc 1",
			Titles: []EntryNode{
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "1", Episode: "1"}},
				{Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "1", Episode: "2"}},
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"}},
				{Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "1", Episode: "4"}},
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 5", Season: "1", Episode: "5"}},
				{Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Ep 6", Season: "1", Episode: "6"}},
			},
		}}}},
	}}
	ch8 := MatchCatalogWithOptions(extPremiereNodes, extPremiereTitles, extPremiereTitles[:6], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 7,
		NativeDVD:  true,
	})
	sugs8 := BuildSuggestionsWithOptions(extPremiereTitles, extPremiereTitles[:6], 7, ch8, BuildOptions{
		Label:         "SIX_EP_SHOW_S1_D1",
		FallbackMedia: "Six Ep Show",
		Season:        1,
		DiscNumber:    1,
	})
	for i := 1; i < 6; i++ {
		wantEp := string(rune('1' + i))
		if sugs8[i].Episode != wantEp {
			t.Fatalf("extended-premiere Disc 1 row %d (title #%d): got E%q, want E%s (%+v)", i, sugs8[i].Title.Number, sugs8[i].Episode, wantEp, sugs8[i])
		}
	}
}
