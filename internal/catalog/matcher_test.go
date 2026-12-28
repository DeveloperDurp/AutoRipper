package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

	choices := MatchCatalogWithOptions(nodes, scan1080p, nil, MatchOptions{Season: 3})
	sugs := BuildSuggestionsWithOptions(scan1080p, nil, 0, choices, BuildOptions{Label: "House of the Dragon The Complete Third Season: Disc 1", FallbackMedia: "House of the Dragon"})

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

func requireSuggestions(t *testing.T, sugs []model.Suggestion, want ...int) map[int]model.Suggestion {
	t.Helper()
	byNum := make(map[int]model.Suggestion, len(sugs))
	for _, s := range sugs {
		byNum[s.Title.Number] = s
	}
	if len(sugs) != len(want) {
		t.Fatalf("got %d suggestions, want titles %v: %+v", len(sugs), want, sugs)
	}
	for _, num := range want {
		if _, ok := byNum[num]; !ok {
			t.Fatalf("missing suggestion for T%d: %+v", num, sugs)
		}
	}
	return byNum
}

func requireEpisodeChoices(t *testing.T, choices Choices, rank, firstTitle int, episodes ...string) {
	t.Helper()
	for i, ep := range episodes {
		num := firstTitle + i
		matches := choices[num][rank]
		if len(matches) != 1 {
			t.Fatalf("T%d: want one match at rank %d, got %+v", num, rank, choices[num])
		}
		for m := range matches {
			if m.Kind != "Episode" || m.Episode != ep {
				t.Fatalf("T%d at rank %d: want E%s, got %+v", num, rank, ep, m)
			}
		}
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
	ch := MatchCatalogWithOptions(nodes, dupScan, nil, MatchOptions{Season: 3})
	sugs := BuildSuggestionsWithOptions(dupScan, nil, 0, ch, BuildOptions{Label: "HOTD", FallbackMedia: "House of the Dragon"})
	requireSuggestions(t, sugs, 4, 5, 8)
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
	if got := MatchCatalogWithOptions(eqNodes, eqScan, nil, MatchOptions{Season: 5}); len(got) != 0 {
		t.Fatalf("expected empty match for equal-runtime disc without Play All, got %+v", got)
	}

	// At the tolerance boundary each scan matches only one episode, so a shared hit
	// cannot mask a missing rejection of near-equal catalog durations.
	eqNodes[0].Releases[0].Discs[0].Titles[1].Duration = "0:21:41"
	nearScan := []model.Title{{Number: 6, Seconds: 1295}, {Number: 9, Seconds: 1304}}
	if got := MatchCatalogWithOptions(eqNodes, nearScan, nil, MatchOptions{Season: 5}); len(got) != 0 {
		t.Fatalf("expected no runtime match for 1298s and 1301s episodes, got %+v", got)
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
	ch := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{GlobalDiscID: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})
	sugs := BuildSuggestionsWithOptions(scan, nil, 0, ch, BuildOptions{Label: "SAMPLE", FallbackMedia: "Sample"})
	if len(sugs) != 1 || !sugs[0].Selected || sugs[0].Episode != "1" {
		t.Fatalf("expected S01E01 selected via GID, got %+v", sugs)
	}

	// Without GID, both tie at RankCatalog -> must be flagged ambiguous!
	ch2 := MatchCatalogWithOptions(nodes, scan, nil, MatchOptions{})
	sugs2 := BuildSuggestionsWithOptions(scan, nil, 0, ch2, BuildOptions{Label: "SAMPLE", FallbackMedia: "Sample"})
	if len(sugs2) != 1 || sugs2[0].Selected || sugs2[0].Confidence != "ambiguous" {
		t.Fatalf("expected ambiguous without GID, got %+v", sugs2)
	}
}

func TestTheDiscDBCacheFallback(t *testing.T) {
	const discID = "1FAC30DB9A1B25577584BAB0EB37668510F9B9DD"
	for _, tc := range []struct {
		name, value, filter string
		byID                bool
	}{
		{"title", "Interstellar", "title:{eq:$q}", false},
		{"disc ID", discID, "releases:{some:{discs:{some:{globalDiscId:{eq:$q}}}}}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Query     string
					Variables map[string]string
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode GraphQL request: %v", err)
				}
				query := strings.Join(strings.Fields(req.Query), "")
				if r.Method != http.MethodPost || !strings.Contains(query, "mediaItems(where:{"+tc.filter+"})") ||
					len(req.Variables) != 1 || req.Variables["q"] != tc.value {
					t.Errorf("unexpected %s lookup: %s %+v", tc.name, r.Method, req)
				}
				if requests.Add(1) > 1 {
					http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
					return
				}
				if tc.byID {
					_, _ = w.Write([]byte(`{"data":{"mediaItems":{"nodes":[{"title":"The Office","year":2005,"releases":[{"discs":[{"titles":[
						{"duration":"0:21:39","item":{"type":"Episode","title":"Cafe Disco","season":"5","episode":"25"}},
						{"duration":"0:21:00","item":{"type":"Episode","title":"Job Fair","season":"4","episode":"17"}},
						{"duration":"0:21:38","item":{"type":"Episode","title":"Invalid","season":"5","episode":"bad"}},
						{"duration":"0:21:38","item":{"type":"Episode","title":"Broke","season":"5","episode":"23"}}
					]}]}]}]}}}`))
					return
				}
				_, _ = w.Write([]byte(`{"data":{"mediaItems":{"nodes":[{"title":"Interstellar","year":2014,"releases":[]}]}}}`))
			}))
			defer srv.Close()

			cacheDir := t.TempDir()
			for _, wantSource := range []string{"live", "cache"} {
				client := NewTheDiscDBClient(cacheDir)
				client.Endpoint = srv.URL
				nodes, src, err := client.Lookup(context.Background(), tc.value, tc.byID)
				if err != nil || src != wantSource || len(nodes) != 1 {
					t.Fatalf("want %s lookup, got nodes=%v src=%q err=%v", wantSource, nodes, src, err)
				}
				if tc.byID {
					media, eps := ExtractSeasonEpisodes(nodes, 5, "")
					want := []model.CatalogEpisode{
						{Season: "5", Episode: "23", Title: "Broke", Seconds: 1298},
						{Season: "5", Episode: "25", Title: "Cafe Disco", Seconds: 1299},
					}
					if media != "The Office" || !slices.Equal(eps, want) {
						t.Fatalf("%s disc lookup: got %q %+v", src, media, eps)
					}
				} else if nodes[0].Title != "Interstellar" || nodes[0].Year != 2014 {
					t.Fatalf("%s title lookup: got %+v", src, nodes)
				}
			}
			if got := requests.Load(); got != 2 {
				t.Fatalf("got %d requests, want live lookup and failed retry", got)
			}
		})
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
	ch := MatchCatalogWithOptions(movieNodes, movieScan, nil, MatchOptions{})
	sugs := BuildSuggestionsWithOptions(movieScan, nil, 0, ch, BuildOptions{Label: "INTERSTELLAR", FallbackMedia: "Interstellar"})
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
	ch2 := MatchCatalogWithOptions(epNodes, epScan, nil, MatchOptions{Season: 1})
	sugs2 := BuildSuggestionsWithOptions(epScan, nil, 0, ch2, BuildOptions{Label: "MINI_SERIES_S1_D1", FallbackMedia: "Mini Series"})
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

func writeEpisodeFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("ok"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func officeSeason5Scan() (titles, order []model.Title) {
	titles = []model.Title{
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
	return titles, []model.Title{titles[0], titles[1], titles[2], titles[4]}
}

func TestFlatRuntimeOfficeSeason5Disc5WithExtrasAndOutputDir(t *testing.T) {
	nodes := officeSeason5Nodes()
	titles, order := officeSeason5Scan()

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
	byNum := requireSuggestions(t, sugs, 1, 2, 3, 4, 6, 17, 18, 19, 22, 30)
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

	// E16, E17, E21 and E22 leave E23..E26 as the only unripped runtime-verified window.
	outDir := t.TempDir()
	writeEpisodeFiles(t, filepath.Join(outDir, "The Office", "Season 05"),
		"The Office - S05e16 - Blood Drive.mkv",
		"The Office - S05e17 - Golden Ticket.mkv",
		"The Office - S05e21 - Michael Scott Paper Company.mkv",
		"The Office - S05e22 - Heavy Competition.mkv",
	)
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
	requireSuggestions(t, sugs2, 1, 2, 3, 4, 6, 17, 18, 19, 22, 30)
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
	// With E16..E20 ripped and no extras, E21-24, E22-25 and E23-26 all remain unripped.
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
	requireEpisodeChoices(t, ch, model.RankFlatCorroborated, 1, "21", "22", "23", "24")
	sugs := BuildSuggestionsWithOptions(titles, titles, 0, ch, BuildOptions{
		Label:            "THE_OFFICE",
		FallbackMedia:    "The Office",
		Season:           5,
		DiscNumber:       4,
		ExistingEpisodes: existing,
	})
	requireSuggestions(t, sugs, 1, 2, 3, 4)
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
	requireSuggestions(t, sugs, 1, 2, 3, 4)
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
	if sugs[3].Kind != "DeletedScene" || sugs[3].Selected || sugs[3].PlexPath != "The Office/Deleted Scenes/The Dundies.mkv" {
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
	writeEpisodeFiles(t, filepath.Join(outDir, "The Office", "Season 05"), "The Office - S05e23 - Broke.mkv")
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
	titles, order := officeSeason5Scan()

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
	requireSuggestions(t, sugs, 1, 2, 3, 4, 6, 17, 18, 19, 22, 30)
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

	// Equal durations bypass disc-runtime matching and force the flat Play All path.
	rangeNodes[0].Releases[0].Discs[0].Titles[0].Duration = "0:22:00"
	flat := MatchCatalogWithOptions(rangeNodes, scan, scan, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true})
	requireEpisodeChoices(t, flat, model.RankFlatLikely, 1, "1-2", "3")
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
	writeEpisodeFiles(t, filepath.Join(outDir, "Flat Eight", "Season 01"),
		"Flat Eight - S01e01 - Episode.mkv",
		"Flat Eight - S01e02 - Episode.mkv",
		"Flat Eight - S01e03 - Episode.mkv",
		"Flat Eight - S01e04 - Episode.mkv",
	)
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
	requireEpisodeChoices(t, ch1, model.RankFlatLikely, 1, "1", "2", "3", "4")
	sugs1 := BuildSuggestionsWithOptions(titles, titles, 0, ch1, BuildOptions{
		Label:            "FLAT_EIGHT_S1_D1",
		FallbackMedia:    "Flat Eight",
		OutputDir:        outDir,
		Season:           1,
		DiscNumber:       1,
		ExistingEpisodes: existing,
	})
	requireSuggestions(t, sugs1, 1, 2, 3, 4)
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
	requireEpisodeChoices(t, ch2, model.RankFlatCorroborated, 1, "5", "6", "7", "8")
	sugs2 := BuildSuggestionsWithOptions(titles, titles, 0, ch2, BuildOptions{
		Label:            "FLAT_EIGHT_S1",
		FallbackMedia:    "Flat Eight",
		OutputDir:        outDir,
		Season:           1,
		ExistingEpisodes: existing,
	})
	requireSuggestions(t, sugs2, 1, 2, 3, 4)
	for i, s := range sugs2 {
		if s.Episode != string(rune('5'+i)) || s.Selected || s.Confidence != "possible" {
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
	// Duplicate destinations can suppress selection even if runtime choices leaked through.
	if len(ch2) != 3 {
		t.Fatalf("DVD tie must leave only T1..T3, got %+v", ch2)
	}
	for num, count := range map[int]int{1: 1, 2: 2, 3: 1} {
		if ranks := ch2[num]; len(ranks) != 1 || len(ranks[model.RankFlatAmbiguous]) != count {
			t.Fatalf("T%d: want %d ambiguous DVD matches only, got %+v", num, count, ranks)
		}
	}
	sugs2 := BuildSuggestionsWithOptions(distinctScan, nil, 0, ch2, BuildOptions{
		Label:         "OVERLAP_SHOW_S1",
		FallbackMedia: "Overlap Show",
		Season:        1,
	})
	requireSuggestions(t, sugs2, 1, 2, 3, 4, 5)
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
	// Only E01 exists -> combined E01-E02 must NOT be marked Exists=true!
	writeEpisodeFiles(t, s1Dir, "Range Show - S01e01 - Part 1.mkv")
	_, eps := ExtractSeasonEpisodes(nodes, 1, outDir)
	if len(eps) != 1 || eps[0].Exists {
		t.Fatalf("expected E01-E02 Exists=false when only E01 is on disk, got %+v", eps)
	}
	// Once E02 also exists -> full span covered, Exists=true.
	writeEpisodeFiles(t, s1Dir, "Range Show - S01e02 - Part 2.mkv")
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
	buildOpts := BuildOptions{
		Label:            "SIX_EP_SHOW_S1_D1",
		FallbackMedia:    "Six Ep Show",
		Season:           1,
		DiscNumber:       1,
		ExistingEpisodes: existing,
	}
	sugs := BuildSuggestionsWithOptions(titles, order, 7, make(Choices), buildOpts)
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

	matchDisc1 := func(name string, entries []EntryNode, scan []model.Title, existing map[int]bool) Choices {
		nodes := []MediaNode{{
			Title:    "Six Ep Show",
			Releases: []ReleaseNode{{Discs: []DiscNode{{Name: name, Titles: entries}}}},
		}}
		return MatchCatalogWithOptions(nodes, scan, scan[:6], MatchOptions{
			Season: 1, DiscNumber: 1, PlayAllNum: 7, NativeDVD: true, ExistingEpisodes: existing,
		})
	}
	reject := func(name string, entries []EntryNode, scan []model.Title) {
		t.Helper()
		if ch := matchDisc1(name, entries, scan, nil); len(ch) != 0 {
			t.Fatalf("Disc 1 must not match E07..E12 on %q, got %+v", name, ch)
		}
	}

	// 2. With E04 missing on disk and only E07..E18 in the catalog, stay anchored at E01.
	var entries []EntryNode
	for ep := 7; ep <= 18; ep++ {
		entries = append(entries, EntryNode{
			Duration: "0:22:00",
			Item:     &ItemNode{Type: "Episode", Title: "Ep", Season: "1", Episode: fmt.Sprintf("%02d", ep)},
		})
	}
	ch := matchDisc1("Disc 2-3", entries, titles, existing)
	sugs2 := BuildSuggestionsWithOptions(titles, order, 7, ch, buildOpts)
	for i := range order {
		if sugs2[i].Episode != string(rune('1'+i)) {
			t.Fatalf("Disc 1 row %d erroneously jumped to episode %q: %+v", i, sugs2[i].Episode, sugs2[i])
		}
	}

	// 3. The only flat window starts at E07.
	reject("Disc 2", entries[:6], titles)

	// 4. Matching DVD sources with and without a catalog disc number.
	dvdSourceEntries := append([]EntryNode(nil), entries[:6]...)
	for i := range dvdSourceEntries {
		dvdSourceEntries[i].SourceFile = fmt.Sprintf("%02d", i+1)
	}
	reject("Disc 2", dvdSourceEntries, titles)
	reject("Season 1", dvdSourceEntries, titles)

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
	distinctEntries := []EntryNode{
		{SourceFile: "01", Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "1", Episode: "7"}},
		{SourceFile: "02", Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "1", Episode: "8"}},
		{SourceFile: "03", Duration: "0:22:10", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "1", Episode: "9"}},
		{SourceFile: "04", Duration: "0:22:15", Item: &ItemNode{Type: "Episode", Title: "Ep 10", Season: "1", Episode: "10"}},
		{SourceFile: "05", Duration: "0:22:20", Item: &ItemNode{Type: "Episode", Title: "Ep 11", Season: "1", Episode: "11"}},
		{SourceFile: "06", Duration: "0:22:25", Item: &ItemNode{Type: "Episode", Title: "Ep 12", Season: "1", Episode: "12"}},
	}
	reject("Disc 2", distinctEntries, distinctTitles)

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
	runEntries := []EntryNode{
		{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "1", Episode: "7"}},
		{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "1", Episode: "8"}},
		{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "1", Episode: "9"}},
		{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 10", Season: "1", Episode: "10"}},
		{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 11", Season: "1", Episode: "11"}},
		{Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Ep 12", Season: "1", Episode: "12"}},
	}
	reject("Disc 2", runEntries, runTitles)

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
	// matchRuns ranks the matching T2..T6 suffix by its length.
	requireEpisodeChoices(t, ch8, 5, 2, "2", "3", "4", "5", "6")
	sugs8 := BuildSuggestionsWithOptions(extPremiereTitles, extPremiereTitles[:6], 7, ch8, BuildOptions{
		Label:         "SIX_EP_SHOW_S1_D1",
		FallbackMedia: "Six Ep Show",
		Season:        1,
		DiscNumber:    1,
	})
	requireSuggestions(t, sugs8, 1, 2, 3, 4, 5, 6, 7)
	for i := 1; i < 6; i++ {
		wantEp := string(rune('1' + i))
		if sugs8[i].Episode != wantEp {
			t.Fatalf("extended-premiere Disc 1 row %d (title #%d): got E%q, want E%s (%+v)", i, sugs8[i].Title.Number, sugs8[i].Episode, wantEp, sugs8[i])
		}
	}
}

func officeSeason7Nodes() []MediaNode {
	return []MediaNode{{
		Title: "The Office",
		Year:  2005,
		Releases: []ReleaseNode{{
			Title: "Season 7 Blu-ray",
			Discs: []DiscNode{
				{
					Name: "Disc 3",
					Titles: []EntryNode{
						{SourceFile: "00017.mpls", Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Threat Level Midnight", Season: "7", Episode: "17"}},
						{SourceFile: "00018.mpls", Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Todd Packer", Season: "7", Episode: "18"}},
						{SourceFile: "00019.mpls", Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Garage Sale", Season: "7", Episode: "19"}},
					},
				},
				{
					Name: "Disc 4",
					Titles: []EntryNode{
						{SourceFile: "00020.mpls", Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Training Day", Season: "7", Episode: "20"}},
						{SourceFile: "00021.mpls", Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Michael's Last Dundies", Season: "7", Episode: "21"}},
						{SourceFile: "00022.mpls", Duration: "0:36:14", Item: &ItemNode{Type: "Episode", Title: "Goodbye, Michael", Season: "7", Episode: "22"}},
						{SourceFile: "00023.mpls", Duration: "0:22:06", Item: &ItemNode{Type: "Episode", Title: "The Inner Circle", Season: "7", Episode: "23"}},
						{SourceFile: "00024.mpls", Duration: "0:22:05", Item: &ItemNode{Type: "Episode", Title: "Dwight K. Schrute, (Acting) Manager", Season: "7", Episode: "24"}},
						{SourceFile: "00025.mpls", Duration: "0:43:00", Item: &ItemNode{Type: "Episode", Title: "Search Committee", Season: "7", Episode: "25-26"}},
						{SourceFile: "00080.mpls", Duration: "0:13:27", Item: &ItemNode{Type: "Extra", Title: "Deleted Scenes", Season: "7"}},
						{SourceFile: "00081.mpls", Duration: "0:06:12", Item: &ItemNode{Type: "Extra", Title: "Bloopers", Season: "7"}},
					},
				},
			},
		}},
	}}
}

func officeSeason7Scan() (titles, order []model.Title, opts MatchOptions) {
	// Exact Office S07 Disc 4 scan: Play All contains #4 (22:07), #5 (34:10 alternate/extra), #6 (22:08), #7 (36:14).
	titles = []model.Title{
		{Number: 1, Seconds: 6879, Chapters: 20, Source: "01"}, // Play All compilation
		{Number: 4, Seconds: 1327, Chapters: 5, Source: "04"},  // 0:22:07 -> S07E20 Training Day
		{Number: 5, Seconds: 2050, Chapters: 5, Source: "05"},  // 0:34:10 -> unmatched interloper
		{Number: 6, Seconds: 1328, Chapters: 5, Source: "06"},  // 0:22:08 -> S07E21 Michael's Last Dundies
		{Number: 7, Seconds: 2174, Chapters: 5, Source: "07"},  // 0:36:14 -> S07E22 Goodbye, Michael
		{Number: 11, Seconds: 807, Chapters: 3, Source: "11"},  // 0:13:27 -> Extra
		{Number: 12, Seconds: 372, Chapters: 2, Source: "12"},  // Bloopers
	}
	return titles, titles[1:5], MatchOptions{
		Season:           7,
		DiscNumber:       4,
		PlayAllNum:       1,
		NativeDVD:        true,
		ExistingEpisodes: map[int]bool{17: true, 18: true, 19: true},
	}
}

func TestPlayAllSubsequenceSkipsInterleavedExtraOrAlternateCut(t *testing.T) {
	nodes := officeSeason7Nodes()
	titles, order, matchOpts := officeSeason7Scan()
	buildOpts := BuildOptions{
		Label:            "THE_OFFICE_S7_D4",
		FallbackMedia:    "The Office",
		Season:           7,
		DiscNumber:       4,
		CatalogSource:    "live",
		ExistingEpisodes: matchOpts.ExistingEpisodes,
	}

	// 1. Without >=2 corroborating extras (E19 is also 22:07, so left-shift slot replacement is runtime-compatible):
	// Matches #4=E20, #6=E21, #7=E22 as "possible" (pre-filled, unselected), and #5 stays blank & unidentified!
	oneExtra := titles[:6]
	ch := MatchCatalogWithOptions(nodes, oneExtra, order, matchOpts)
	sugs := BuildSuggestionsWithOptions(oneExtra, order, 1, ch, buildOpts)
	byNum := requireSuggestions(t, sugs, 1, 4, 5, 6, 7, 11)
	wantEps := map[int]struct{ ep, title string }{
		4: {"20", "Training Day"},
		6: {"21", "Michael's Last Dundies"},
		7: {"22", "Goodbye, Michael"},
	}
	for num, want := range wantEps {
		s := byNum[num]
		if s.Episode != want.ep || s.EpisodeTitle != want.title {
			t.Fatalf("T%d: got S%sE%s %q, want E%s %q", num, s.Season, s.Episode, s.EpisodeTitle, want.ep, want.title)
		}
		if s.Confidence != "possible" || s.Selected {
			t.Fatalf("T%d: expected possible + unselected when E19 left-shift is runtime-compatible without extras anchor, got conf=%q sel=%v", num, s.Confidence, s.Selected)
		}
	}
	if s5 := byNum[5]; s5.Episode != "" || s5.EpisodeTitle != "" || s5.Selected || s5.Confidence != "unidentified" {
		t.Fatalf("T5 interloper must remain blank, unidentified, and unselected (not collide with E21), got %+v", s5)
	}

	// 2. With >=2 matching extras on Disc 4 (ruling out Disc 3's E19): promotes #4, #6, #7 to likely + auto-selected!
	ch2 := MatchCatalogWithOptions(nodes, titles, order, matchOpts)
	sugs2 := BuildSuggestionsWithOptions(titles, order, 1, ch2, buildOpts)
	byNum2 := requireSuggestions(t, sugs2, 1, 4, 5, 6, 7, 11, 12)
	for num, want := range wantEps {
		s := byNum2[num]
		if s.Episode != want.ep || s.EpisodeTitle != want.title || s.Confidence != "likely" || !s.Selected {
			t.Fatalf("extras-anchored T%d: expected likely+selected E%s %q, got %+v", num, want.ep, want.title, s)
		}
	}
	if s5 := byNum2[5]; s5.Episode != "" || s5.Selected {
		t.Fatalf("extras-anchored T5 interloper must stay blank and unselected, got %+v", s5)
	}

	// 3. When preceding episode E19 has a distinct runtime (no slot-replacement conflict at all):
	// promotes #4, #6, #7 to likely + auto-selected even with zero extras and empty ExistingEpisodes!
	distinctPrevNodes := officeSeason7Nodes()
	distinctPrevNodes[0].Releases[0].Discs[0].Titles[2].Duration = "0:25:00" // E19 = 25:00 != 22:07
	ch3 := MatchCatalogWithOptions(distinctPrevNodes, titles[:5], order, MatchOptions{
		Season:     7,
		PlayAllNum: 1,
		NativeDVD:  true,
	})
	sugs3 := BuildSuggestionsWithOptions(titles[:5], order, 1, ch3, BuildOptions{
		Label:         "THE_OFFICE_S7",
		FallbackMedia: "The Office",
		Season:        7,
	})
	byNum3 := requireSuggestions(t, sugs3, 1, 4, 5, 6, 7)
	for num, want := range wantEps {
		s := byNum3[num]
		if s.Episode != want.ep || s.Confidence != "likely" || !s.Selected {
			t.Fatalf("conflict-free T%d: expected likely+selected E%s, got %+v", num, want.ep, s)
		}
	}
	if s5 := byNum3[5]; s5.Episode != "" || s5.Selected {
		t.Fatalf("conflict-free T5 interloper must stay blank and unselected, got %+v", s5)
	}
}

func requireRuntimeOwner(t *testing.T, rows map[int]model.Suggestion, owner, rejected int, episode string) {
	t.Helper()
	if s := rows[owner]; !s.Selected || s.Episode != episode || s.ConfidenceRank != model.RankDiscRuntime+2 {
		t.Fatalf("T%d should retain the two-episode disc runtime match for E%s, got %+v", owner, episode, s)
	}
	if s := rows[rejected]; s.Selected || s.Episode == episode {
		t.Fatalf("T%d should stay unselected and leave E%s to T%d, got %+v", rejected, episode, owner, s)
	}
}

func TestPlayAllSubsequenceSafetyAgainstAmbiguityAndSlotReplacement(t *testing.T) {
	nodes := officeSeason7Nodes()

	// 1. Duplicate-duration ambiguity: three ~22:07 titles plus an interloper before 36:14 ->
	// no contiguous 3-title run exists, and multiple subsequences ([#4,#5,#8], [#4,#7,#8], [#5,#7,#8])
	// match E20..E22. DP must reject all of them!
	dupTitles := []model.Title{
		{Number: 4, Seconds: 1327, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1328, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 2050, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 1327, Chapters: 5, Source: "07"},
		{Number: 8, Seconds: 2174, Chapters: 5, Source: "08"},
	}
	dupNodes := officeSeason7Nodes()
	dupNodes[0].Releases[0].Discs[0].Titles[2].Duration = "0:25:00" // E19 distinct so only E20..E22 fits
	chDup := MatchCatalogWithOptions(dupNodes, dupTitles, dupTitles, MatchOptions{Season: 7, NativeDVD: true})
	if len(chDup) != 0 {
		t.Fatalf("expected ambiguous duplicate-duration Play All subsequence to produce no match, got %+v", chDup)
	}

	// 2. Slot-replacement extended-episode disc: #4=E20 (22:07), #5=E21 Extended (34:10), #6=E22 (36:14), #7=E23 (22:06).
	// Interloper-skip would align [#4,#6,#7] to [E21,E22,E23], but left-shifting #4 to E20 is runtime-compatible -> MUST NOT auto-select!
	extMidTitles := []model.Title{
		{Number: 4, Seconds: 1327, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 2050, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 2174, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 1326, Chapters: 5, Source: "07"},
	}
	chExt := MatchCatalogWithOptions(nodes, extMidTitles, extMidTitles, MatchOptions{Season: 7, NativeDVD: true})
	sugsExt := BuildSuggestionsWithOptions(extMidTitles, extMidTitles, 0, chExt, BuildOptions{
		Label:         "THE_OFFICE_S7",
		FallbackMedia: "The Office",
		Season:        7,
	})
	for _, s := range sugsExt {
		if s.Selected {
			t.Fatalf("slot-replacement candidate T%d must NOT be auto-selected: %+v", s.Title.Number, s)
		}
	}

	// 3. Flat-runtime season with an interloper in Play All must NOT trigger non-flat subsequence matching.
	flatNodes := officeSeason5Nodes()
	flatTitles := []model.Title{
		{Number: 1, Seconds: 1298, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 2050, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1299, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1298, Chapters: 5, Source: "04"},
	}
	chFlat := MatchCatalogWithOptions(flatNodes, flatTitles, flatTitles, MatchOptions{Season: 5, NativeDVD: true})
	if len(chFlat) != 0 {
		t.Fatalf("flat-runtime Play All with interloper must not produce subsequence matches, got %+v", chFlat)
	}

	// 4. 5-title Play All with an interloper before a 3-episode contiguous suffix:
	// contiguous matchRuns matches #6,#7,#8 (len 3), and matchSubsequenceRuns upgrades to all 4 (#4,#6,#7,#8 -> E20..E23).
	fiveTitles := []model.Title{
		{Number: 4, Seconds: 1327, Chapters: 5, Source: "04"}, // E20
		{Number: 5, Seconds: 2050, Chapters: 5, Source: "05"}, // interloper
		{Number: 6, Seconds: 1328, Chapters: 5, Source: "06"}, // E21
		{Number: 7, Seconds: 2174, Chapters: 5, Source: "07"}, // E22
		{Number: 8, Seconds: 1326, Chapters: 5, Source: "08"}, // E23
	}
	ch5 := MatchCatalogWithOptions(dupNodes, fiveTitles, fiveTitles, MatchOptions{Season: 7, NativeDVD: true})
	sugs5 := BuildSuggestionsWithOptions(fiveTitles, fiveTitles, 0, ch5, BuildOptions{
		Label:         "THE_OFFICE_S7",
		FallbackMedia: "The Office",
		Season:        7,
	})
	by5 := requireSuggestions(t, sugs5, 4, 5, 6, 7, 8)
	for num, wantEp := range map[int]string{4: "20", 6: "21", 7: "22", 8: "23"} {
		if s := by5[num]; s.Episode != wantEp || !s.Selected || s.Confidence != "likely" {
			t.Fatalf("5-title T%d: expected likely+selected E%s, got %+v", num, wantEp, s)
		}
	}
	if s5 := by5[5]; s5.Episode != "" || s5.Selected {
		t.Fatalf("5-title interloper T5 must stay blank and unselected, got %+v", s5)
	}

	// 5. Disc 1 with internal interloper pins first episode to E01 (likely+selected),
	// while Disc 1 with leading interloper does NOT shift #2 onto E01.
	disc1Nodes := []MediaNode{{
		Title: "Disc1 Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{
			Name: "Disc 1",
			Titles: []EntryNode{
				{Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "1"}},
				{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Second", Season: "1", Episode: "2"}},
				{Duration: "0:36:14", Item: &ItemNode{Type: "Episode", Title: "Third", Season: "1", Episode: "3"}},
			},
		}}}},
	}}
	disc1Internal := []model.Title{
		{Number: 1, Seconds: 1327, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 2050, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1328, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 2174, Chapters: 5, Source: "04"},
	}
	chD1 := MatchCatalogWithOptions(disc1Nodes, disc1Internal, disc1Internal, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true})
	sugsD1 := BuildSuggestionsWithOptions(disc1Internal, disc1Internal, 0, chD1, BuildOptions{
		Label: "DISC1_SHOW_S1_D1", FallbackMedia: "Disc1 Show", Season: 1, DiscNumber: 1,
	})
	if sugsD1[0].Episode != "1" || !sugsD1[0].Selected || sugsD1[1].Episode != "" || sugsD1[1].Selected || sugsD1[2].Episode != "2" || !sugsD1[2].Selected || sugsD1[3].Episode != "3" || !sugsD1[3].Selected {
		t.Fatalf("unexpected Disc 1 internal-interloper suggestions: %+v", sugsD1)
	}

	disc1Leading := []model.Title{
		{Number: 1, Seconds: 2050, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1327, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1328, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 2174, Chapters: 5, Source: "04"},
	}
	if chD1Lead := MatchCatalogWithOptions(disc1Nodes, disc1Leading, disc1Leading, MatchOptions{Season: 1, DiscNumber: 1, NativeDVD: true}); len(chD1Lead) != 0 {
		t.Fatalf("Disc 1 leading-interloper must not shift T2 onto E01, got %+v", chD1Lead)
	}

	// 6. 3-title Play All with 2 non-flat episodes + 1 interloper: matches as possible (unselected), never auto-selects.
	threeTitles := []model.Title{
		{Number: 4, Seconds: 1328, Chapters: 5, Source: "04"}, // E21
		{Number: 5, Seconds: 2050, Chapters: 5, Source: "05"}, // interloper
		{Number: 6, Seconds: 2174, Chapters: 5, Source: "06"}, // E22
	}
	ch3 := MatchCatalogWithOptions(nodes, threeTitles, threeTitles, MatchOptions{Season: 7, NativeDVD: true})
	sugs3 := BuildSuggestionsWithOptions(threeTitles, threeTitles, 0, ch3, BuildOptions{
		Label: "THE_OFFICE_S7", FallbackMedia: "The Office", Season: 7,
	})
	if sugs3[0].Episode != "21" || sugs3[0].Selected || sugs3[0].Confidence != "possible" ||
		sugs3[1].Episode != "" || sugs3[1].Selected ||
		sugs3[2].Episode != "22" || sugs3[2].Selected || sugs3[2].Confidence != "possible" {
		t.Fatalf("unexpected 2-of-3 Play All subsequence suggestions: %+v", sugs3)
	}

	// 7. Conflicting releases (standard cut vs extended E21 cut at 34:10 on full Disc 4) with
	// corroborating extras must NOT auto-select both #5 and #6 as E21!
	conflictNodes := officeSeason7Nodes()
	extDisc4Titles := append([]EntryNode(nil), conflictNodes[0].Releases[0].Discs[1].Titles...)
	extDisc4Titles[1] = EntryNode{
		SourceFile: "00021.mpls",
		Duration:   "0:34:10",
		Item:       &ItemNode{Type: "Episode", Title: "Michael's Last Dundies (Producer's Cut)", Season: "7", Episode: "21"},
	}
	conflictNodes[0].Releases = append(conflictNodes[0].Releases, ReleaseNode{
		Title: "Season 7 Extended Edition",
		Discs: []DiscNode{{
			Name:   "Disc 4",
			Titles: extDisc4Titles,
		}},
	})
	conflictTitles, conflictOrder, matchOpts := officeSeason7Scan()
	buildOpts := BuildOptions{
		Label:         "THE_OFFICE_S7_D4",
		FallbackMedia: "The Office",
		Season:        7,
		DiscNumber:    4,
	}
	chConflict := MatchCatalogWithOptions(conflictNodes, conflictTitles, conflictOrder, matchOpts)
	sugsConflict := BuildSuggestionsWithOptions(conflictTitles, conflictOrder, 1, chConflict, buildOpts)
	requireSuggestions(t, sugsConflict, 1, 4, 5, 6, 7, 11, 12)
	for _, s := range sugsConflict {
		if s.Selected {
			t.Fatalf("conflicting releases must NOT auto-select T%d (%+v)", s.Title.Number, s)
		}
	}

	// 8. Incompatible contiguous run on skipped title: catalog E07..E13 [1320,1330,1340,1350,1330,1360,1340]
	// and Play All [1320,1330,1360,1340,1350]. matchRuns matches [#2,#3,#4]->[E11,E12,E13], while
	// subsequence matches [#1,#2,#4,#5]->[E07,E08,E09,E10]. Skipped #3 must NOT remain selected as E12,
	// and competing runs must prevent auto-selection!
	incompatNodes := []MediaNode{{
		Title: "Incompatible Run Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{
			Name: "Season 1",
			Titles: []EntryNode{
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "1", Episode: "7"}},
				{Duration: "0:22:10", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "1", Episode: "8"}},
				{Duration: "0:22:20", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "1", Episode: "9"}},
				{Duration: "0:22:30", Item: &ItemNode{Type: "Episode", Title: "Ep 10", Season: "1", Episode: "10"}},
				{Duration: "0:22:10", Item: &ItemNode{Type: "Episode", Title: "Ep 11", Season: "1", Episode: "11"}},
				{Duration: "0:22:40", Item: &ItemNode{Type: "Episode", Title: "Ep 12", Season: "1", Episode: "12"}},
				{Duration: "0:22:20", Item: &ItemNode{Type: "Episode", Title: "Ep 13", Season: "1", Episode: "13"}},
			},
		}}}},
	}}
	incompatTitles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1330, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1360, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1340, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1350, Chapters: 5, Source: "05"},
	}
	chIncompat := MatchCatalogWithOptions(incompatNodes, incompatTitles, incompatTitles, MatchOptions{Season: 1, NativeDVD: true})
	sugsIncompat := BuildSuggestionsWithOptions(incompatTitles, incompatTitles, 0, chIncompat, BuildOptions{
		Label: "INCOMPAT_SHOW_S1", FallbackMedia: "Incompatible Run Show", Season: 1,
	})
	for _, s := range sugsIncompat {
		if s.Selected {
			t.Fatalf("incompatible contiguous run vs subsequence must NOT auto-select T%d (%+v)", s.Title.Number, s)
		}
		if s.Title.Number == 3 && s.Episode != "" {
			t.Fatalf("skipped T3 must NOT keep orphaned rank-3 E12 match: %+v", s)
		}
	}

	// 9. Competing ambiguous window at the same length L must prevent promoting another window:
	// E07..E09 [1320,1326,1332] matches Play All [1320,1324,1328,1332] in 2 ways (within ±3s),
	// while E10..E12 [1320,1324,1332] matches in 1 way. E10..E12 must NOT be auto-selected!
	ambigCompNodes := []MediaNode{{
		Title: "Ambiguous Compete Show",
		Releases: []ReleaseNode{{Discs: []DiscNode{{
			Name: "Season 1",
			Titles: []EntryNode{
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "1", Episode: "7"}},
				{Duration: "0:22:06", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "1", Episode: "8"}},
				{Duration: "0:22:12", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "1", Episode: "9"}},
				{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 10", Season: "1", Episode: "10"}},
				{Duration: "0:22:04", Item: &ItemNode{Type: "Episode", Title: "Ep 11", Season: "1", Episode: "11"}},
				{Duration: "0:22:12", Item: &ItemNode{Type: "Episode", Title: "Ep 12", Season: "1", Episode: "12"}},
			},
		}}}},
	}}
	ambigCompTitles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1324, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1328, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1332, Chapters: 5, Source: "04"},
	}
	chAmbigComp := MatchCatalogWithOptions(ambigCompNodes, ambigCompTitles, ambigCompTitles, MatchOptions{Season: 1, NativeDVD: true})
	sugsAmbigComp := BuildSuggestionsWithOptions(ambigCompTitles, ambigCompTitles, 0, chAmbigComp, BuildOptions{
		Label: "AMBIG_SHOW_S1", FallbackMedia: "Ambiguous Compete Show", Season: 1,
	})
	for _, s := range sugsAmbigComp {
		if s.Selected {
			t.Fatalf("competing multi-alignment window E07-09 must prevent auto-selecting T%d (%+v)", s.Title.Number, s)
		}
	}

	// 10. Retained stronger match (matchDiscRuntimes on a 2-ep extended E21/E22 disc) must block
	// a standard subsequence from also selecting #6 as E21.
	extendedNodes := func(release, duration string) []MediaNode {
		nodes := officeSeason7Nodes()
		nodes[0].Releases = append(nodes[0].Releases, ReleaseNode{
			Title: release,
			Discs: []DiscNode{{
				Name: "Disc 4",
				Titles: []EntryNode{
					{SourceFile: "00021.mpls", Duration: duration, Item: &ItemNode{Type: "Episode", Title: "Michael's Last Dundies (Producer's Cut)", Season: "7", Episode: "21"}},
					nodes[0].Releases[0].Discs[1].Titles[2], // E22
				},
			}},
		})
		return nodes
	}
	shortExtNodes := extendedNodes("Season 7 Extended Mini-Disc", "0:34:10")
	chShortExt := MatchCatalogWithOptions(shortExtNodes, conflictTitles, conflictOrder, matchOpts)
	sugsShortExt := BuildSuggestionsWithOptions(conflictTitles, conflictOrder, 1, chShortExt, buildOpts)
	byShortExt := requireSuggestions(t, sugsShortExt, 1, 4, 5, 6, 7, 11, 12)
	requireRuntimeOwner(t, byShortExt, 5, 6, "21")

	// 11. Incomplete sibling release missing E20 (only E21..E24) must NOT erase the full release's
	// slot-replacement conflict on extMidTitles and auto-select #4 as E21.
	partialSiblingNodes := officeSeason7Nodes()
	partialSiblingNodes[0].Releases = append(partialSiblingNodes[0].Releases, ReleaseNode{
		Title: "Partial Community Upload (E21-E24 Only)",
		Discs: []DiscNode{{
			Name:   "Disc 4",
			Titles: append([]EntryNode(nil), partialSiblingNodes[0].Releases[0].Discs[1].Titles[1:5]...),
		}},
	})
	chPartialSib := MatchCatalogWithOptions(partialSiblingNodes, extMidTitles, extMidTitles, MatchOptions{
		Season:    7,
		NativeDVD: true,
	})
	sugsPartialSib := BuildSuggestionsWithOptions(extMidTitles, extMidTitles, 0, chPartialSib, BuildOptions{
		Label:         "THE_OFFICE_S7",
		FallbackMedia: "The Office",
		Season:        7,
	})
	for _, s := range sugsPartialSib {
		if s.Selected {
			t.Fatalf("incomplete sibling release must NOT clear slot conflict and auto-select T%d (%+v)", s.Title.Number, s)
		}
	}

	// 12. Retained stronger match on a title OUTSIDE Play All (T8 at 35:10 matching extended E21
	// via matchDiscRuntimes) must still block a standard Play All subsequence from selecting T6 as E21.
	outsideExtNodes := extendedNodes("Season 7 Outside-Order Extended Cut", "0:35:10")
	outsideTitles := append(append([]model.Title(nil), conflictTitles...), model.Title{
		Number: 8, Seconds: 2110, Chapters: 5, Source: "08", // 0:35:10 outside Play All order
	})
	chOutside := MatchCatalogWithOptions(outsideExtNodes, outsideTitles, conflictOrder, matchOpts)
	sugsOutside := BuildSuggestionsWithOptions(outsideTitles, conflictOrder, 1, chOutside, buildOpts)
	byOutside := requireSuggestions(t, sugsOutside, 1, 4, 5, 6, 7, 8, 11, 12)
	requireRuntimeOwner(t, byOutside, 8, 6, "21")

	// 13. Even without extras and with a 5th Play All title (T10=1326s for E23) enabling a
	// rank-3 contiguous run T6/T7/T10 -> E21..E23, retained stronger owner T8 (extended E21)
	// must prune the conflicting weak run so T6 is NOT selected alongside T8!
	noExtrasTitles := []model.Title{
		{Number: 1, Seconds: 8205, Chapters: 25, Source: "01"},
		{Number: 4, Seconds: 1327, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 2050, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 1328, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 2174, Chapters: 5, Source: "07"},
		{Number: 10, Seconds: 1326, Chapters: 5, Source: "10"}, // E23
		{Number: 8, Seconds: 2110, Chapters: 5, Source: "08"},  // 0:35:10 extended E21 outside Play All
	}
	noExtrasOrder := noExtrasTitles[1:6]
	chNoEx := MatchCatalogWithOptions(outsideExtNodes, noExtrasTitles, noExtrasOrder, matchOpts)
	sugsNoEx := BuildSuggestionsWithOptions(noExtrasTitles, noExtrasOrder, 1, chNoEx, buildOpts)
	byNoEx := requireSuggestions(t, sugsNoEx, 1, 4, 5, 6, 7, 8, 10)
	requireRuntimeOwner(t, byNoEx, 8, 6, "21")

	// 14. Flat fallback must NOT reselect a rejected episode after weak runs are dropped:
	// Play All T1..T3 = 1318, 1322, 1320 against a full S2 E6..E9 release and a partial S2 E6..E8 release.
	flatFallbackNodes := []MediaNode{{
		Title: "Flat Fallback Show",
		Releases: []ReleaseNode{
			{
				Title: "Full S2",
				Discs: []DiscNode{{
					Name: "Disc 2",
					Titles: []EntryNode{
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 6", Season: "2", Episode: "6"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "2", Episode: "7"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "2", Episode: "8"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "2", Episode: "9"}},
					},
				}},
			},
			{
				Title: "Partial S2 (E6-E8 Only)",
				Discs: []DiscNode{{
					Name: "Disc 2",
					Titles: []EntryNode{
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 6", Season: "2", Episode: "6"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "2", Episode: "7"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 8", Season: "2", Episode: "8"}},
					},
				}},
			},
		},
	}}
	flatFallbackOrder := []model.Title{
		{Number: 1, Seconds: 1318, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1322, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1320, Chapters: 5, Source: "03"},
	}

	// 14a. Confirmed T3=S03E09 drops both S2 weak runs; matchFlatPlayAll must NOT promote partial S2 E6..E8.
	chFlatConf := MatchCatalogWithOptions(flatFallbackNodes, flatFallbackOrder, flatFallbackOrder, MatchOptions{
		Season:     2,
		DiscNumber: 2,
		NativeDVD:  true,
		ConfirmedTitleEpisodes: map[int]ConfirmedEpisode{
			3: {Season: "3", EpStart: 9, EpEnd: 9},
		},
	})
	if len(chFlatConf) != 0 {
		t.Fatalf("matchFlatPlayAll must NOT promote S02E06-08 when T3 is confirmed as S03E09, got %+v", chFlatConf)
	}

	// 14b. Retained non-Play-All owners (T8=S02E08 Producer's Cut at 2110s, T9=S02E09 at 2174s via matchDiscRuntimes)
	// prune the weak runs; matchFlatPlayAll must NOT select standard E8 alongside retained T8.
	flatRetainedNodes := append([]MediaNode(nil), flatFallbackNodes...)
	flatRetainedNodes[0].Releases = append(append([]ReleaseNode(nil), flatFallbackNodes[0].Releases...), ReleaseNode{
		Title: "Extended Cut Mini-Disc",
		Discs: []DiscNode{{
			Name: "Bonus Disc",
			Titles: []EntryNode{
				{Duration: "0:35:10", Item: &ItemNode{Type: "Episode", Title: "Ep 8 (Producer's Cut)", Season: "2", Episode: "8"}},
				{Duration: "0:36:14", Item: &ItemNode{Type: "Episode", Title: "Ep 9", Season: "2", Episode: "9"}},
			},
		}},
	})
	flatRetainedTitles := append(append([]model.Title(nil), flatFallbackOrder...),
		model.Title{Number: 8, Seconds: 2110, Chapters: 5, Source: "08"},
		model.Title{Number: 9, Seconds: 2174, Chapters: 5, Source: "09"},
	)
	chFlatRetained := MatchCatalogWithOptions(flatRetainedNodes, flatRetainedTitles, flatFallbackOrder, MatchOptions{
		Season:     2,
		DiscNumber: 2,
		NativeDVD:  true,
	})
	sugsFlatRetained := BuildSuggestionsWithOptions(flatRetainedTitles, flatFallbackOrder, 0, chFlatRetained, BuildOptions{
		Label: "FLAT_FALLBACK_S2_D2", FallbackMedia: "Flat Fallback Show", Season: 2, DiscNumber: 2,
	})
	byFlatRet := requireSuggestions(t, sugsFlatRetained, 1, 2, 3, 8, 9)
	requireRuntimeOwner(t, byFlatRet, 8, 3, "8")
}

func TestHasEpisodeGap(t *testing.T) {
	if HasEpisodeGap([]model.CatalogEpisode{
		{Season: "8", Episode: "1"},
		{Season: "8", Episode: "2"},
		{Season: "8", Episode: "3-4"},
		{Season: "8", Episode: "5"},
	}) {
		t.Fatal("expected contiguous season with combined span to report no gap")
	}
	if HasEpisodeGap([]model.CatalogEpisode{
		{Season: "1", Episode: "10"},
		{Season: "2", Episode: "1"},
	}) {
		t.Fatal("expected season transition S01E10 -> S02E01 to report no gap")
	}
	if !HasEpisodeGap([]model.CatalogEpisode{
		{Season: "8", Episode: "5"},
		{Season: "8", Episode: "7"},
	}) {
		t.Fatal("expected gap between S08E05 and S08E07 to be detected")
	}
}

func TestOfficeSeason8Disc1ShortDurationAndSiblingReleaseRecovery(t *testing.T) {
	nodes := []MediaNode{
		{
			Title: "The Office",
			Year:  2005,
			Releases: []ReleaseNode{
				{
					Title: "2020 Complete Series Blu-ray",
					Discs: []DiscNode{
						{
							Name: "Season Eight Disc One",
							Titles: []EntryNode{
								{SourceFile: "00800.mpls", Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "The List", Season: "8", Episode: "1"}},
								{SourceFile: "00801.mpls", Duration: "0:22:09", Item: &ItemNode{Type: "Episode", Title: "The Incentive", Season: "8", Episode: "2"}},
								{SourceFile: "00802.mpls", Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Lotto", Season: "8", Episode: "3"}},
								{SourceFile: "00803.mpls", Duration: "0:22:06", Item: &ItemNode{Type: "Episode", Title: "Garden Party", Season: "8", Episode: "4"}},
								{SourceFile: "00804.mpls", Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Spooked", Season: "8", Episode: "5"}},
								{SourceFile: "00257.mpls", Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "Doomsday", Season: "8", Episode: "6"}},
								{SourceFile: "00300.mpls", Duration: "0:30:41", Item: &ItemNode{Type: "DeletedScene", Title: "Deleted Scenes", Season: "8"}},
								{SourceFile: "00304.m2ts", Duration: "0:05:56", Item: &ItemNode{Type: "DeletedScene", Title: "The Incentive", Season: "8", Episode: "2"}},
								{SourceFile: "00306.m2ts", Duration: "0:04:01", Item: &ItemNode{Type: "DeletedScene", Title: "Lotto Deleted Scenes", Season: "8", Episode: "3"}},
								{SourceFile: "00308.m2ts", Duration: "0:04:46", Item: &ItemNode{Type: "DeletedScene", Title: "Garden Party Deleted Scenes", Season: "8", Episode: "4"}},
							},
						},
						{
							Name: "Season Eight Disc Two",
							Titles: []EntryNode{
								{SourceFile: "00800.mpls", Duration: "0:22:09", Item: &ItemNode{Type: "Episode", Title: "Pam's Replacement", Season: "8", Episode: "7"}},
								{SourceFile: "00801.mpls", Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Gettysburg", Season: "8", Episode: "8"}},
							},
						},
					},
				},
				{
					Title: "The Complete Series - Superfan Extended Episodes",
					Discs: []DiscNode{{
						Name: "Season 8 Disc 1",
						Titles: []EntryNode{
							{SourceFile: "00007.mpls", Duration: "0:29:44", Item: &ItemNode{Type: "Episode", Title: "The List", Season: "8", Episode: "1"}},
							{SourceFile: "00012.mpls", Duration: "0:33:04", Item: &ItemNode{Type: "Episode", Title: "Doomsday", Season: "8", Episode: "6"}},
							{SourceFile: "00013.mpls", Duration: "0:30:16", Item: &ItemNode{Type: "Episode", Title: "Fundraiser", Season: "8", Episode: "9"}},
						},
					}},
				},
			},
		},
		{
			// Different-year namesake show must never be merged into The Office (2005).
			Title: "The Office",
			Year:  2001,
			Releases: []ReleaseNode{{
				Title: "UK Complete Series",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{SourceFile: "00001.mpls", Duration: "0:29:00", Item: &ItemNode{Type: "Episode", Title: "Wrong UK Episode", Season: "8", Episode: "10"}},
					},
				}},
			}},
		},
	}

	media, eps := ExtractSeasonEpisodes(nodes, 8, "")
	if media != "The Office" {
		t.Fatalf("expected media 'The Office', got %q", media)
	}
	if HasEpisodeGap(eps) {
		t.Fatalf("expected no gap after recovery, got %+v", eps)
	}
	if len(eps) != 9 {
		t.Fatalf("expected 9 episodes (1..9, excluding 2001 UK ep 10), got %d: %+v", len(eps), eps)
	}
	if eps[0].Episode != "1" || eps[0].Seconds != 1328 {
		t.Fatalf("expected S08E01 to keep standard runtime 1328s, got %+v", eps[0])
	}
	if eps[5].Episode != "6" || eps[5].Title != "Doomsday" || eps[5].Seconds != 0 {
		t.Fatalf("expected S08E06 Doomsday recovered with Seconds=0, got %+v", eps[5])
	}
	if eps[8].Episode != "9" || eps[8].Title != "Fundraiser" || eps[8].Seconds != 0 {
		t.Fatalf("expected S08E09 Fundraiser supplemented from Superfan with Seconds=0, got %+v", eps[8])
	}

	// Exact Disc 1 layout: 6 Play All episodes + 4 matching Deleted Scenes.
	titles := []model.Title{
		{Number: 5, Seconds: 1329, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 1330, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 1327, Chapters: 5, Source: "07"},
		{Number: 8, Seconds: 1327, Chapters: 5, Source: "08"},
		{Number: 9, Seconds: 7964, Chapters: 25, Source: "09"},
		{Number: 10, Seconds: 1327, Chapters: 5, Source: "10"},
		{Number: 11, Seconds: 1326, Chapters: 5, Source: "11"},
		{Number: 13, Seconds: 1840, Chapters: 7, Source: "13"},
		{Number: 15, Seconds: 356, Chapters: 2, Source: "15"},
		{Number: 16, Seconds: 242, Chapters: 2, Source: "16"},
		{Number: 17, Seconds: 287, Chapters: 2, Source: "17"},
	}
	order := []model.Title{titles[0], titles[1], titles[2], titles[3], titles[5], titles[6]}

	ch := MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:     8,
		DiscNumber: 1,
		PlayAllNum: 9,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(titles, order, 9, ch, BuildOptions{
		Label:         "THE_OFFICE",
		FallbackMedia: "The Office",
		Season:        8,
		DiscNumber:    1,
	})
	wantTitles := []string{"The List", "The Incentive", "Lotto", "Garden Party", "Spooked", "Doomsday"}
	for i, wantTitle := range wantTitles {
		wantEp := string(rune('1' + i))
		if sugs[i].Episode != wantEp || sugs[i].EpisodeTitle != wantTitle {
			t.Fatalf("Play All row %d: got ep=%q title=%q, want ep=%q title=%q", i, sugs[i].Episode, sugs[i].EpisodeTitle, wantEp, wantTitle)
		}
		if sugs[i].Selected {
			t.Fatalf("Play All row %d should remain unselected (possible) when E06 duration was missing, got %+v", i, sugs[i])
		}
		if sugs[i].Confidence != "possible" {
			t.Fatalf("Play All row %d: got confidence %q, want possible", i, sugs[i].Confidence)
		}
	}
}

func TestExtractSeasonEpisodesPreservesCombinedSpanWhenSupplementing(t *testing.T) {
	nodes := []MediaNode{
		{
			Title: "Combined Show",
			Year:  2010,
			Releases: []ReleaseNode{{
				Title: "Season 1 Blu-ray",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
						{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Fourth Episode", Season: "1", Episode: "4"}},
					},
				}},
			}},
		},
		{
			Title: "Combined Show",
			Year:  2010,
			Releases: []ReleaseNode{{
				Title: "TVMaze Episode Guide",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Item: &ItemNode{Type: "Episode", Title: "Premiere Pt 1", Season: "1", Episode: "1"}},
						{Item: &ItemNode{Type: "Episode", Title: "Premiere Pt 2", Season: "1", Episode: "2"}},
						{Item: &ItemNode{Type: "Episode", Title: "Third Episode", Season: "1", Episode: "3"}},
						{Item: &ItemNode{Type: "Episode", Title: "Fourth Episode", Season: "1", Episode: "4"}},
					},
				}},
			}},
		},
	}
	_, eps := ExtractSeasonEpisodes(nodes, 1, "")
	if len(eps) != 3 {
		t.Fatalf("expected 3 entries [1-2, 3, 4], got %+v", eps)
	}
	if eps[0].Episode != "1-2" || eps[0].Seconds != 2520 || eps[1].Episode != "3" || eps[1].Title != "Third Episode" || eps[2].Episode != "4" || eps[2].Seconds != 1320 {
		t.Fatalf("unexpected merged combined-span list: %+v", eps)
	}
}

func TestExtractSeasonEpisodesShortCombinedSpanPreservedOverTVMazeAndExtendedEpisodeRuntimeCleared(t *testing.T) {
	t.Run("same-release short-duration combined span E01-02 is preserved when TVMaze supplements E04", func(t *testing.T) {
		nodes := []MediaNode{
			{
				Title: "Short Combined Show",
				Year:  2011,
				Releases: []ReleaseNode{{
					Title: "Season 1 Blu-ray",
					Discs: []DiscNode{{
						Titles: []EntryNode{
							{Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Third Ep", Season: "1", Episode: "3"}},
							{Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Fifth Ep", Season: "1", Episode: "5"}},
						},
					}},
				}},
			},
			{
				Title: "Short Combined Show",
				Year:  2011,
				Releases: []ReleaseNode{{
					Title: "TVMaze Episode Guide",
					Discs: []DiscNode{{
						Titles: []EntryNode{
							{Item: &ItemNode{Type: "Episode", Title: "Premiere Pt 1", Season: "1", Episode: "1"}},
							{Item: &ItemNode{Type: "Episode", Title: "Premiere Pt 2", Season: "1", Episode: "2"}},
							{Item: &ItemNode{Type: "Episode", Title: "Third Ep", Season: "1", Episode: "3"}},
							{Item: &ItemNode{Type: "Episode", Title: "Fourth Ep", Season: "1", Episode: "4"}},
							{Item: &ItemNode{Type: "Episode", Title: "Fifth Ep", Season: "1", Episode: "5"}},
						},
					}},
				}},
			},
		}
		_, eps := ExtractSeasonEpisodes(nodes, 1, "")
		if len(eps) != 4 {
			t.Fatalf("expected 4 entries [1-2, 3, 4, 5], got %+v", eps)
		}
		if eps[0].Episode != "1-2" || eps[0].Title != "Two-Part Premiere" || eps[0].Seconds != 0 {
			t.Fatalf("expected combined E01-02 preserved with Seconds=0, got %+v", eps[0])
		}
		if eps[1].Episode != "3" || eps[1].Seconds != 1328 || eps[2].Episode != "4" || eps[2].Title != "Fourth Ep" || eps[3].Episode != "5" {
			t.Fatalf("unexpected remaining entries: %+v", eps[1:])
		}
	})

	t.Run("episode-level Producer's Cut in generic sibling release clears runtime when supplemented", func(t *testing.T) {
		nodes := []MediaNode{{
			Title: "The Office",
			Year:  2005,
			Releases: []ReleaseNode{
				{
					Title: "2020 Complete Series Blu-ray",
					Discs: []DiscNode{{
						Titles: []EntryNode{
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Training Day", Season: "7", Episode: "20"}},
							{Duration: "0:22:09", Item: &ItemNode{Type: "Episode", Title: "Goodbye, Michael", Season: "7", Episode: "22"}},
						},
					}},
				},
				{
					Title: "Season 7 Bonus Edition",
					Discs: []DiscNode{{
						Titles: []EntryNode{
							{Duration: "0:34:10", Item: &ItemNode{Type: "Episode", Title: "Michael's Last Dundies (Producer's Cut)", Season: "7", Episode: "21"}},
						},
					}},
				},
			},
		}}
		_, eps := ExtractSeasonEpisodes(nodes, 7, "")
		if len(eps) != 3 {
			t.Fatalf("expected 3 episodes [20, 21, 22], got %+v", eps)
		}
		if eps[1].Episode != "21" || eps[1].Seconds != 0 {
			t.Fatalf("expected Producer's Cut runtime cleared to 0 when supplemented, got %+v", eps[1])
		}
	})
}

func TestMatchFlatPlayAllIncompleteExtrasAnchoredDiscAllowsTVMazeWindow(t *testing.T) {
	nodes := []MediaNode{
		{
			Title: "Partial Disc Show",
			Year:  2011,
			Releases: []ReleaseNode{{
				Title: "Blu-ray",
				Discs: []DiscNode{{
					Name: "Season 8 Disc 1",
					Titles: []EntryNode{
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
						{Duration: "0:22:09", Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
						{Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
						{Duration: "0:22:06", Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
						{Duration: "0:22:07", Item: &ItemNode{Type: "Episode", Title: "Ep 5", Season: "8", Episode: "5"}},
						// E06 completely missing from Blu-ray Disc 1!
						{Duration: "0:05:56", Item: &ItemNode{Type: "DeletedScene", Title: "Deleted 1", Season: "8"}},
						{Duration: "0:04:01", Item: &ItemNode{Type: "DeletedScene", Title: "Deleted 2", Season: "8"}},
					},
				}},
			}},
		},
		{
			Title: "Partial Disc Show",
			Year:  2011,
			Releases: []ReleaseNode{{
				Title: "TVMaze Episode Guide",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 5", Season: "8", Episode: "5"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 6", Season: "8", Episode: "6"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 7", Season: "8", Episode: "7"}},
					},
				}},
			}},
		},
	}
	titles := []model.Title{
		{Number: 1, Seconds: 1328, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1329, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1327, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 1326, Chapters: 5, Source: "04"},
		{Number: 5, Seconds: 1327, Chapters: 5, Source: "05"},
		{Number: 6, Seconds: 1326, Chapters: 5, Source: "06"},
		{Number: 7, Seconds: 7963, Chapters: 30, Source: "07"},
		{Number: 8, Seconds: 356, Chapters: 2, Source: "08"},
		{Number: 9, Seconds: 241, Chapters: 2, Source: "09"},
	}
	order := titles[:6]
	ch := MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:     8,
		DiscNumber: 1,
		PlayAllNum: 7,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(titles, order, 7, ch, BuildOptions{
		Label:         "PARTIAL_DISC_SHOW",
		FallbackMedia: "Partial Disc Show",
		Season:        8,
		DiscNumber:    1,
		CatalogSource: "tvmaze",
	})
	for i := 0; i < 6; i++ {
		wantEp := string(rune('1' + i))
		if sugs[i].Episode != wantEp || sugs[i].EpisodeTitle != "Ep "+wantEp || sugs[i].Selected {
			t.Fatalf("row %d: expected unselected Ep %s, got %+v", i, wantEp, sugs[i])
		}
	}
}

func TestMatchFlatPlayAllPartialExtrasDoesNotAutoSelectCrossDiscWindow(t *testing.T) {
	// Disc 1 has E01-E03; Disc 2 has E04-E05 (E06 missing) + 2 matching extras.
	// Scanned Disc 2 has 3 flat-runtime titles + those 2 extras, with E01-E02 already ripped.
	// The superset extras rule must NOT apply to timed windows, so E03-E05 (crossing Disc 1->2)
	// must never be matched or auto-selected at RankFlatLikely.
	nodes := []MediaNode{{
		Title: "Cross Disc Show",
		Year:  2014,
		Releases: []ReleaseNode{{
			Title: "Season 1 Blu-ray",
			Discs: []DiscNode{
				{
					Name: "Season 1 Disc 1",
					Titles: []EntryNode{
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "1", Episode: "1"}},
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "1", Episode: "2"}},
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"}},
					},
				},
				{
					Name: "Season 1 Disc 2",
					Titles: []EntryNode{
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "1", Episode: "4"}},
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 5", Season: "1", Episode: "5"}},
						{Duration: "0:05:56", Item: &ItemNode{Type: "DeletedScene", Title: "Disc 2 Del 1", Season: "1"}},
						{Duration: "0:04:01", Item: &ItemNode{Type: "DeletedScene", Title: "Disc 2 Del 2", Season: "1"}},
					},
				},
			},
		}},
	}}
	titles := []model.Title{
		{Number: 1, Seconds: 1328, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1328, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1328, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 3984, Chapters: 15, Source: "04"},
		{Number: 5, Seconds: 356, Chapters: 2, Source: "05"},
		{Number: 6, Seconds: 241, Chapters: 2, Source: "06"},
	}
	order := titles[:3]
	ch := MatchCatalogWithOptions(nodes, titles, order, MatchOptions{
		Season:           1,
		DiscNumber:       2,
		PlayAllNum:       4,
		NativeDVD:        true,
		ExistingEpisodes: map[int]bool{1: true, 2: true},
	})
	sugs := BuildSuggestionsWithOptions(titles, order, 4, ch, BuildOptions{
		Label:            "CROSS_DISC_SHOW_S1_D2",
		FallbackMedia:    "Cross Disc Show",
		Season:           1,
		DiscNumber:       2,
		ExistingEpisodes: map[int]bool{1: true, 2: true},
	})
	for i := 0; i < 3; i++ {
		if sugs[i].Selected {
			t.Fatalf("Play All row %d must NOT be auto-selected across discs: %+v", i, sugs[i])
		}
		if sugs[i].EpisodeTitle == "Ep 3" || sugs[i].EpisodeTitle == "Ep 4" || sugs[i].EpisodeTitle == "Ep 5" {
			t.Fatalf("Play All row %d must NOT match cross-disc window E03-E05: %+v", i, sugs[i])
		}
	}
}

func TestEmptyDurationEntryDoesNotQualifyShortStubRecovery(t *testing.T) {
	nodes := []MediaNode{{
		Title: "Untimed Plus Stub Show",
		Year:  2015,
		Releases: []ReleaseNode{{
			Title: "Partial Guide",
			Discs: []DiscNode{{
				Titles: []EntryNode{
					{Duration: "", Item: &ItemNode{Type: "Episode", Title: "Ep 1 Untimed", Season: "1", Episode: "1"}},
					{Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "Ep 2 Stub", Season: "1", Episode: "2"}},
				},
			}},
		}},
	}}
	_, eps := ExtractSeasonEpisodes(nodes, 1, "")
	if len(eps) != 1 || eps[0].Episode != "1" {
		t.Fatalf("expected 7s stub NOT recovered when season lacks positive duration, got %+v", eps)
	}
	titles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1320, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 2640, Chapters: 10, Source: "03"},
	}
	ch := MatchCatalogWithOptions(nodes, titles, titles[:2], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 3,
		NativeDVD:  true,
	})
	if len(ch) != 0 {
		t.Fatalf("expected no match when only untimed E01 + 7s stub E02 exist, got %+v", ch)
	}
}

func siblingDisc2Suggestions(t *testing.T, media, label string, sibling EntryNode) []model.Suggestion {
	t.Helper()
	nodes := []MediaNode{{
		Title: media,
		Year:  2017,
		Releases: []ReleaseNode{
			{
				Title: "Standard Blu-ray",
				Discs: []DiscNode{
					{
						Name: "Season 1 Disc 1",
						Titles: []EntryNode{
							{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "1", Episode: "1"}},
							{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "1", Episode: "2"}},
						},
					},
					{
						Name: "Season 1 Disc 2",
						Titles: []EntryNode{
							{Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"}},
							{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "1", Episode: "4"}},
						},
					},
				},
			},
			{
				Title: "Alternate Edition Blu-ray",
				Discs: []DiscNode{{
					Name:   "Season 1 Disc 2",
					Titles: []EntryNode{sibling},
				}},
			},
		},
	}}
	titles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1320, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 2640, Chapters: 10, Source: "03"},
	}
	ch := MatchCatalogWithOptions(nodes, titles, titles[:2], MatchOptions{
		Season:     1,
		DiscNumber: 2,
		PlayAllNum: 3,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(titles, titles[:2], 3, ch, BuildOptions{
		Label:         label,
		FallbackMedia: media,
		Season:        1,
		DiscNumber:    2,
	})
	requireSuggestions(t, sugs, 1, 2, 3)
	return sugs
}

func TestSiblingCombinedSpanDoesNotCreateFalseRuntimeUniqueness(t *testing.T) {
	// Release 1: Disc 1 has timed E01 & E02 (22m); Disc 2 has 7s E03 & timed E04 (22m).
	// Release 2 (sibling edition): combined E03-04 (44m).
	// On a 2-title 22m Disc 2 with no extras/history, sibling E03-04 must NOT filter out
	// Release 1's E03 windows and falsely promote Disc 1's E01-E02 to RankFlatLikely.
	sugs := siblingDisc2Suggestions(t, "Sibling Combined Show", "SIBLING_COMBINED_SHOW_S1_D2", EntryNode{
		Duration: "0:44:00", Item: &ItemNode{Type: "Episode", Title: "Ep 3-4 Combined", Season: "1", Episode: "3-4"},
	})
	for i := 0; i < 2; i++ {
		if sugs[i].Selected {
			t.Fatalf("Play All row %d must NOT be auto-selected on Disc 2: %+v", i, sugs[i])
		}
	}
}

func TestDisplacedShortStubDoesNotCreateFalseRuntimeUniqueness(t *testing.T) {
	// Release 1: Disc 1 has timed E01 & E02 (22:00); Disc 2 has 7s E03 & timed E04 (22:00).
	// Release 2 (sibling): timed E03 lasting 22:08 (outside 3s tolerance of scanned 22:00).
	// Displacing the 7s E03 stub with sibling's 22:08 E03 removes both E03 windows; the remaining
	// Disc 1 E01-E02 window must NOT be treated as runtime-unique and auto-selected on Disc 2.
	sugs := siblingDisc2Suggestions(t, "Displaced Stub Show", "DISPLACED_STUB_SHOW_S1_D2", EntryNode{
		Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"},
	})
	for i := 0; i < 2; i++ {
		if sugs[i].Selected {
			t.Fatalf("Play All row %d must NOT be auto-selected on Disc 2 when E03 stub was displaced: %+v", i, sugs[i])
		}
	}
}

func TestSupplementedReleaseSuppressesRawTVMazeSpellingAmbiguity(t *testing.T) {
	// Primary has E01/E02; sibling edition only has Disc 2 (E04/E05); TVMaze has E01-E05 with
	// slightly different E02 title spelling.
	// Stage 1 must defer the sibling's all-TVMaze Disc 1 window to Stage 2 so the primary's
	// merged window wins unambiguously and all three suggestions keep their episode numbers.
	nodes := []MediaNode{
		{
			Title: "Spelling Show",
			Year:  2018,
			Releases: []ReleaseNode{
				{
					Title: "Season 1 Blu-ray",
					Discs: []DiscNode{{
						Name: "Season 1 Disc 1",
						Titles: []EntryNode{
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "The List", Season: "1", Episode: "1"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "The Incentive", Season: "1", Episode: "2"}},
						},
					}},
				},
				{
					Title: "Season 1 Disc 2 Only Release",
					Discs: []DiscNode{{
						Name: "Season 1 Disc 2",
						Titles: []EntryNode{
							// 7-second placeholder with alt spelling must yield to primary's timed "The Incentive".
							{Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "The Incentive!", Season: "1", Episode: "2"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Lotto", Season: "1", Episode: "3"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Garden Party", Season: "1", Episode: "4"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Spooked", Season: "1", Episode: "5"}},
						},
					}},
				},
			},
		},
		{
			Title: "Spelling Show",
			Year:  2018,
			Releases: []ReleaseNode{{
				Title: "TVMaze Episode Guide",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Item: &ItemNode{Type: "Episode", Title: "The List", Season: "1", Episode: "1"}},
						{Item: &ItemNode{Type: "Episode", Title: "The Incentive!", Season: "1", Episode: "2"}},
						{Item: &ItemNode{Type: "Episode", Title: "Lotto", Season: "1", Episode: "3"}},
						{Item: &ItemNode{Type: "Episode", Title: "Garden Party", Season: "1", Episode: "4"}},
						{Item: &ItemNode{Type: "Episode", Title: "Spooked", Season: "1", Episode: "5"}},
					},
				}},
			}},
		},
	}
	titles := []model.Title{
		{Number: 1, Seconds: 1328, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1328, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1328, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 3984, Chapters: 15, Source: "04"},
	}
	ch := MatchCatalogWithOptions(nodes, titles, titles[:3], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 4,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(titles, titles[:3], 4, ch, BuildOptions{
		Label:         "SPELLING_SHOW_S1_D1",
		FallbackMedia: "Spelling Show",
		Season:        1,
		DiscNumber:    1,
		CatalogSource: "tvmaze",
	})
	wantEps := []string{"1", "2", "3"}
	wantTitles := []string{"The List", "The Incentive", "Lotto"}
	for i := range wantEps {
		if sugs[i].Confidence == "ambiguous" || sugs[i].Episode != wantEps[i] || sugs[i].EpisodeTitle != wantTitles[i] {
			t.Fatalf("row %d: expected unambiguous ep %s (%q), got %+v", i, wantEps[i], wantTitles[i], sugs[i])
		}
		if sugs[i].Selected {
			t.Fatalf("row %d: metadata-supplemented window must remain unselected, got %+v", i, sugs[i])
		}
	}

	// Also verify when no timed entry covers E02: release A has timed E01/E04 + 7s E02 "The Incentive",
	// release B has only timed E01, and TVMaze has E01-E05 with E02 "The Incentive!".
	// Release B must borrow A's 7s E02 placeholder before TVMaze so E02 stays unambiguous.
	stubNodes := []MediaNode{
		{
			Title: "Spelling Show",
			Year:  2018,
			Releases: []ReleaseNode{
				{
					Title: "Release A",
					Discs: []DiscNode{{
						Name: "Season 1 Disc 1",
						Titles: []EntryNode{
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "The List", Season: "1", Episode: "1"}},
							{Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "The Incentive", Season: "1", Episode: "2"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Garden Party", Season: "1", Episode: "4"}},
						},
					}},
				},
				{
					Title: "Release B",
					Discs: []DiscNode{{
						Name: "Season 1 Disc 1",
						Titles: []EntryNode{
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "The List", Season: "1", Episode: "1"}},
						},
					}},
				},
			},
		},
		nodes[1],
	}
	chStub := MatchCatalogWithOptions(stubNodes, titles, titles[:3], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 4,
		NativeDVD:  true,
	})
	sugsStub := BuildSuggestionsWithOptions(titles, titles[:3], 4, chStub, BuildOptions{
		Label:         "SPELLING_SHOW_S1_D1",
		FallbackMedia: "Spelling Show",
		Season:        1,
		DiscNumber:    1,
		CatalogSource: "tvmaze",
	})
	for i := range wantEps {
		if sugsStub[i].Confidence == "ambiguous" || sugsStub[i].Episode != wantEps[i] || sugsStub[i].EpisodeTitle != wantTitles[i] {
			t.Fatalf("stub-sibling row %d: expected unambiguous ep %s (%q), got %+v", i, wantEps[i], wantTitles[i], sugsStub[i])
		}
		if sugsStub[i].Selected {
			t.Fatalf("stub-sibling row %d: must remain unselected, got %+v", i, sugsStub[i])
		}
	}
}

func TestMatchCatalogDoesNotSupplementAcrossDifferentYearNamesakes(t *testing.T) {
	// Timed US (2005) E01 + untimed UK (2001) E02 must NOT merge into one Disc 1 match.
	nodes := []MediaNode{
		{
			Title: "The Office",
			Year:  2005,
			Releases: []ReleaseNode{{
				Title: "US Blu-ray",
				Discs: []DiscNode{{
					Name: "Season 1 Disc 1",
					Titles: []EntryNode{
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Pilot", Season: "1", Episode: "1"}},
					},
				}},
			}},
		},
		{
			Title: "The Office",
			Year:  2001,
			Releases: []ReleaseNode{{
				Title: "UK Metadata Guide",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Item: &ItemNode{Type: "Episode", Title: "Work Experience", Season: "1", Episode: "2"}},
					},
				}},
			}},
		},
	}
	titles := []model.Title{
		{Number: 1, Seconds: 1328, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1328, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 2656, Chapters: 10, Source: "03"},
	}
	ch := MatchCatalogWithOptions(nodes, titles, titles[:2], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 3,
		NativeDVD:  true,
	})
	if len(ch) != 0 {
		t.Fatalf("expected UK (2001) untimed E02 NOT to merge with US (2005) timed E01, got %+v", ch)
	}
}

func TestMixedSiblingAndTVMazeWindowDoesNotSplitCombinedPremiere(t *testing.T) {
	// Primary has timed 42m E01-02; sibling has timed 22m E03 & E04; TVMaze has separate E01..E04.
	// On three 22-minute titles on Disc 1, sibling's timed E03 must NOT borrow split TVMaze E01/E02
	// to form [TVMaze E01, TVMaze E02, E03] while the picker preserves E01-02.
	nodes := []MediaNode{
		{
			Title: "Combined Mixed Show",
			Year:  2016,
			Releases: []ReleaseNode{
				{
					Title: "Season 1 Blu-ray",
					Discs: []DiscNode{{
						Name: "Season 1 Disc 1",
						Titles: []EntryNode{
							{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
						},
					}},
				},
				{
					Title: "Season 1 Disc 2 Sibling",
					Discs: []DiscNode{{
						Name: "Season 1 Disc 2",
						Titles: []EntryNode{
							// 7-second E02 placeholder must yield to primary's timed combined E01-02.
							{Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "Premiere Pt 2", Season: "1", Episode: "2"}},
							{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Third Episode", Season: "1", Episode: "3"}},
							{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Fourth Episode", Season: "1", Episode: "4"}},
						},
					}},
				},
			},
		},
		{
			Title: "Combined Mixed Show",
			Year:  2016,
			Releases: []ReleaseNode{{
				Title: "TVMaze Episode Guide",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Item: &ItemNode{Type: "Episode", Title: "Premiere Pt 1", Season: "1", Episode: "1"}},
						{Item: &ItemNode{Type: "Episode", Title: "Premiere Pt 2", Season: "1", Episode: "2"}},
						{Item: &ItemNode{Type: "Episode", Title: "Third Episode", Season: "1", Episode: "3"}},
						{Item: &ItemNode{Type: "Episode", Title: "Fourth Episode", Season: "1", Episode: "4"}},
					},
				}},
			}},
		},
	}
	titles := []model.Title{
		{Number: 1, Seconds: 1320, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1320, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 1320, Chapters: 5, Source: "03"},
		{Number: 4, Seconds: 3960, Chapters: 15, Source: "04"},
	}
	ch := MatchCatalogWithOptions(nodes, titles, titles[:3], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 4,
		NativeDVD:  true,
	})
	sugs := BuildSuggestionsWithOptions(titles, titles[:3], 4, ch, BuildOptions{
		Label:         "COMBINED_MIXED_SHOW_S1_D1",
		FallbackMedia: "Combined Mixed Show",
		Season:        1,
		DiscNumber:    1,
		CatalogSource: "tvmaze",
	})
	for i := 0; i < 3; i++ {
		if sugs[i].EpisodeTitle == "Premiere Pt 1" || sugs[i].EpisodeTitle == "Premiere Pt 2" {
			t.Fatalf("row %d: mixed sibling+TVMaze window split primary E01-02 into %+v", i, sugs[i])
		}
	}

	// Also verify when release A has a 7s combined E01-02 + 22:08 E04/E05, and release B has 22:00 E03:
	// release B must borrow A's 7s E01-02 placeholder before TVMaze so B never splits E01-02 into Pt 1/Pt 2.
	stubCombinedNodes := []MediaNode{
		{
			Title: "Combined Mixed Show",
			Year:  2016,
			Releases: []ReleaseNode{
				{
					Title: "Release A",
					Discs: []DiscNode{{
						Name: "Season 1",
						Titles: []EntryNode{
							{Duration: "0:00:07", Item: &ItemNode{Type: "Episode", Title: "Two-Part Premiere", Season: "1", Episode: "1-2"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Fourth Episode", Season: "1", Episode: "4"}},
							{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Fifth Episode", Season: "1", Episode: "5"}},
						},
					}},
				},
				{
					Title: "Release B",
					Discs: []DiscNode{{
						Name: "Season 1",
						Titles: []EntryNode{
							{Duration: "0:22:00", Item: &ItemNode{Type: "Episode", Title: "Third Episode", Season: "1", Episode: "3"}},
						},
					}},
				},
			},
		},
		nodes[1],
	}
	chStubComb := MatchCatalogWithOptions(stubCombinedNodes, titles, titles[:3], MatchOptions{
		Season:     1,
		DiscNumber: 1,
		PlayAllNum: 4,
		NativeDVD:  true,
	})
	sugsStubComb := BuildSuggestionsWithOptions(titles, titles[:3], 4, chStubComb, BuildOptions{
		Label:         "COMBINED_MIXED_SHOW_S1_D1",
		FallbackMedia: "Combined Mixed Show",
		Season:        1,
		DiscNumber:    1,
		CatalogSource: "tvmaze",
	})
	for i := 0; i < 3; i++ {
		if sugsStubComb[i].EpisodeTitle == "Premiere Pt 1" || sugsStubComb[i].EpisodeTitle == "Premiere Pt 2" {
			t.Fatalf("stub-combined row %d: release B split release A's 7s E01-02 into %+v", i, sugsStubComb[i])
		}
	}
}

func TestWeakStage1AmbiguousMatchDoesNotSuppressCorroboratedUnrippedTail(t *testing.T) {
	// Primary has E01/E02 with runtimes outside tolerance and E03 matching 22:08; E01-E03 already exist.
	// TVMaze has E01-E05. On Disc 2 (two 22:08 titles), Stage 1's weak RankFlatAmbiguous on [E03, E04]
	// must NOT block Stage 2's corroborated unripped tail [E04, E05] at RankFlatCorroborated.
	nodes := []MediaNode{
		{
			Title: "Weak Stage1 Tail Show",
			Year:  2013,
			Releases: []ReleaseNode{{
				Title: "Season 8 Blu-ray",
				Discs: []DiscNode{{
					Name: "Season 8 Disc 1",
					Titles: []EntryNode{
						{Duration: "0:25:00", Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
						{Duration: "0:25:00", Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
						{Duration: "0:22:08", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
					},
				}},
			}},
		},
		{
			Title: "Weak Stage1 Tail Show",
			Year:  2013,
			Releases: []ReleaseNode{{
				Title: "TVMaze Episode Guide",
				Discs: []DiscNode{{
					Titles: []EntryNode{
						{Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "8", Episode: "1"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "8", Episode: "2"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "8", Episode: "3"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "8", Episode: "4"}},
						{Item: &ItemNode{Type: "Episode", Title: "Ep 5", Season: "8", Episode: "5"}},
					},
				}},
			}},
		},
	}
	titles := []model.Title{
		{Number: 1, Seconds: 1328, Chapters: 5, Source: "01"},
		{Number: 2, Seconds: 1328, Chapters: 5, Source: "02"},
		{Number: 3, Seconds: 2656, Chapters: 10, Source: "03"},
	}
	existing := map[int]bool{1: true, 2: true, 3: true}
	ch := MatchCatalogWithOptions(nodes, titles, titles[:2], MatchOptions{
		Season:           8,
		DiscNumber:       2,
		PlayAllNum:       3,
		NativeDVD:        true,
		ExistingEpisodes: existing,
	})
	sugs := BuildSuggestionsWithOptions(titles, titles[:2], 3, ch, BuildOptions{
		Label:            "WEAK_STAGE1_TAIL_SHOW_S8_D2",
		FallbackMedia:    "Weak Stage1 Tail Show",
		Season:           8,
		DiscNumber:       2,
		CatalogSource:    "tvmaze",
		ExistingEpisodes: existing,
	})
	if sugs[0].Episode != "4" || sugs[0].EpisodeTitle != "Ep 4" || sugs[0].Selected {
		t.Fatalf("expected title 1 unselected S08E04 Ep 4, got %+v", sugs[0])
	}
	if sugs[1].Episode != "5" || sugs[1].EpisodeTitle != "Ep 5" || sugs[1].Selected {
		t.Fatalf("expected title 2 unselected S08E05 Ep 5, got %+v", sugs[1])
	}
}

func TestConfirmedEpisodeDoesNotCountAsStandaloneExtraAnchor(t *testing.T) {
	nodes := []MediaNode{{
		Title: "Extras Anchor Show",
		Releases: []ReleaseNode{{
			Title: "Season 1",
			Discs: []DiscNode{
				{
					Name: "Season 1 Disc 1",
					Titles: []EntryNode{
						{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Ep 1", Season: "1", Episode: "1"}},
						{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Ep 2", Season: "1", Episode: "2"}},
					},
				},
				{
					Name: "Season 1 Disc 2",
					Titles: []EntryNode{
						{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Ep 3", Season: "1", Episode: "3"}},
						{Duration: "0:42:00", Item: &ItemNode{Type: "Episode", Title: "Ep 4", Season: "1", Episode: "4"}},
						{Duration: "0:10:00", Item: &ItemNode{Type: "Extra", Title: "Behind the Scenes"}},
						{Duration: "0:12:00", Item: &ItemNode{Type: "Extra", Title: "Deleted Scenes"}},
					},
				},
			},
		}},
	}}
	titles := []model.Title{
		{Number: 1, Seconds: 2520},
		{Number: 2, Seconds: 2520},
		{Number: 3, Seconds: 5040}, // Play All
		{Number: 4, Seconds: 600},  // genuine extra 1
		{Number: 5, Seconds: 720},  // genuine extra 2, or confirmed E05
	}
	existing := map[int]bool{1: true, 2: true}

	run := func(confirmed map[int]ConfirmedEpisode) []model.Suggestion {
		ch := MatchCatalogWithOptions(nodes, titles, titles[:2], MatchOptions{
			Season:                 1,
			DiscNumber:             2,
			PlayAllNum:             3,
			ExistingEpisodes:       existing,
			ConfirmedTitleEpisodes: confirmed,
		})
		return BuildSuggestionsWithOptions(titles, titles[:2], 3, ch, BuildOptions{
			Label:            "EXTRAS_ANCHOR_SHOW_S1_D2",
			FallbackMedia:    "Extras Anchor Show",
			Season:           1,
			DiscNumber:       2,
			ExistingEpisodes: existing,
		})
	}

	sugsConf := run(map[int]ConfirmedEpisode{5: {Season: "1", EpStart: 5, EpEnd: 5}})
	if sugsConf[0].Episode != "3" || sugsConf[1].Episode != "4" || sugsConf[0].Selected || sugsConf[1].Selected {
		t.Fatalf("confirmed E05 must not count as extra anchor; want unselected E03/E04, got %+v, %+v", sugsConf[0], sugsConf[1])
	}

	sugsExtras := run(nil)
	if sugsExtras[0].Episode != "3" || sugsExtras[1].Episode != "4" || !sugsExtras[0].Selected || !sugsExtras[1].Selected {
		t.Fatalf("two genuine extras should auto-select E03/E04, got %+v, %+v", sugsExtras[0], sugsExtras[1])
	}
}

func TestMovieDVDBonusMatch(t *testing.T) {
	titles := []model.Title{{Number: 1, Source: "01", Seconds: 5400}, {Number: 2, Source: "02", Seconds: 180}}
	entries := []EntryNode{
		{SourceFile: "01", Duration: "1:30:00", Item: &ItemNode{Type: "MainMovie", Title: "Movie"}},
		{SourceFile: "02", Duration: "0:03:00", Item: &ItemNode{Type: "Extra", Title: "Behind the Scenes"}},
	}
	nodes := []MediaNode{{Title: "Movie", Releases: []ReleaseNode{{Discs: []DiscNode{{Titles: entries}}}}}}
	ch := MatchCatalogWithOptions(nodes, titles, nil, MatchOptions{NativeDVD: true})
	rows := requireSuggestions(t, BuildSuggestionsWithOptions(titles, nil, 0, ch, BuildOptions{}), 1, 2)
	if !rows[1].Selected || rows[2].Selected || rows[2].ConfidenceRank != model.RankDVDSource ||
		rows[2].PlexPath != "Movie/Behind The Scenes/Behind the Scenes.mkv" {
		t.Fatalf("unexpected movie DVD selection: %+v", rows)
	}
}

func TestBonusRequiresUniqueDirectMatch(t *testing.T) {
	var titles []model.Title
	ch := Choices{}
	m := model.Match{Kind: "Extra", Media: "Show", Title: "Reel"}
	for i, rank := range []int{model.RankDiscRuntime, model.RankCatalog, model.RankCatalog, model.RankDiscID} {
		titles = append(titles, model.Title{Number: i})
		ch.add(i, rank, m)
	}
	ch.add(1, model.RankCatalog, model.Match{Kind: "Extra", Media: "Show", Title: "Interview"})
	for _, row := range BuildSuggestionsWithOptions(titles, nil, 0, ch, BuildOptions{}) {
		if row.Selected || row.Title.Number < 2 && row.PlexPath != "" ||
			row.Title.Number >= 2 && (row.Confidence != "ambiguous" || row.PlexPath != "Show/Other/Reel.mkv") {
			t.Fatalf("unexpected weak, ambiguous or duplicate bonus: %+v", row)
		}
	}
}
