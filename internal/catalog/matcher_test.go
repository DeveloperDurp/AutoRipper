package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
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
