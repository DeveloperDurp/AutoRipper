package catalog

import (
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestDiscRuntimeRespectsConfirmedSpans(t *testing.T) {
	titles := []model.Title{{Number: 1, Seconds: 1230}, {Number: 2, Seconds: 1400}, {Number: 3, Seconds: 600}}
	entries := []EntryNode{
		{Duration: "0:20:30", Item: &ItemNode{Type: "Episode", Title: "Premiere", Season: "01", Episode: "1-2"}},
		{Duration: "0:23:20", Item: &ItemNode{Type: "Episode", Title: "Third", Season: "01", Episode: "3"}},
		{Duration: "0:10:00", Item: &ItemNode{Type: "Extra", Title: "Commentary"}},
	}
	nodes := []MediaNode{{Title: "Show", Releases: []ReleaseNode{{Discs: []DiscNode{{Titles: entries}}}}}}
	for _, tc := range []struct {
		name  string
		owner int
		span  ConfirmedEpisode
		rank  int
	}{
		{"same mapping", 1, ConfirmedEpisode{"1", 1, 2}, model.RankDiscRuntime + 3},
		{"shorter span", 1, ConfirmedEpisode{"1", 1, 1}, 0},
		{"different season", 1, ConfirmedEpisode{"2", 1, 2}, 0},
		{"another title owns end", 3, ConfirmedEpisode{"1", 2, 2}, 0},
		{"unrelated confirmed episode cannot corroborate as extra", 3, ConfirmedEpisode{"1", 4, 4}, model.RankDiscRuntime + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := MatchOptions{ConfirmedTitleEpisodes: map[int]ConfirmedEpisode{tc.owner: tc.span}}
			choices := MatchCatalogWithOptions(nodes, titles, nil, opts)
			got := BuildSuggestionsWithOptions(titles, nil, 0, choices, BuildOptions{})
			if len(got) != 3 || got[0].ConfidenceRank != tc.rank || got[1].ConfidenceRank != tc.rank || (tc.owner == 3 && got[2].ConfidenceRank != 0) {
				t.Fatalf("want episode rank %d and no conflicting extra, got %+v", tc.rank, got)
			}
		})
	}
}

func TestDVDSourceRequiresDistinctPhysicalTitles(t *testing.T) {
	titles := []model.Title{{Number: 1, Source: "01", Seconds: 1230}, {Number: 2, Source: "02", Seconds: 1400}}
	entries := []EntryNode{
		{SourceFile: "01", Duration: "0:20:30", Item: &ItemNode{Type: "Episode", Title: "First", Season: "1", Episode: "1"}},
		{SourceFile: "01", Duration: "0:20:30", Item: &ItemNode{Type: "Episode", Title: "Second", Season: "1", Episode: "2"}},
		{SourceFile: "02", Duration: "0:23:20", Item: &ItemNode{Type: "Episode", Title: "Third", Season: "1", Episode: "3"}},
	}
	nodes := []MediaNode{{Title: "Show", Releases: []ReleaseNode{{Discs: []DiscNode{{Titles: entries}}}}}}
	choices := MatchCatalogWithOptions(nodes, titles, nil, MatchOptions{NativeDVD: true})
	got := BuildSuggestionsWithOptions(titles, nil, 0, choices, BuildOptions{})
	if len(got) != 2 || got[0].ConfidenceRank >= model.RankDVDSource || got[1].ConfidenceRank >= model.RankDVDSource || got[0].Selected || got[1].Selected {
		t.Fatalf("reused title lent whole-disc confidence: %+v", got)
	}

	// Distinct titles can share the same source and duration when segment maps distinguish them.
	titles[0].Segments = "A"
	titles = append(titles, model.Title{Number: 3, Source: "01", Seconds: 1230, Segments: "B"})
	entries[0].SegmentMap, entries[1].SegmentMap = "A", "B"
	choices = MatchCatalogWithOptions(nodes, titles, nil, MatchOptions{NativeDVD: true})
	got = BuildSuggestionsWithOptions(titles, nil, 0, choices, BuildOptions{})
	if len(got) != 3 {
		t.Fatalf("missing distinct titles: %+v", got)
	}
	for i, ep := range []string{"1", "3", "2"} {
		if got[i].Episode != ep || got[i].ConfidenceRank != model.RankDVDSource || !got[i].Selected {
			t.Fatalf("expected catalog episode %s, got %+v", ep, got[i])
		}
	}

	// Two bonus titles share a source and duration. Only the matching segment is eligible.
	titles = append(titles,
		model.Title{Number: 4, Source: "03", Seconds: 180, Segments: "A"},
		model.Title{Number: 5, Source: "03", Seconds: 180, Segments: "B"},
	)
	nodes[0].Releases[0].Discs[0].Titles = append(entries, EntryNode{
		SourceFile: "03", SegmentMap: "A", Duration: "0:03:00", Item: &ItemNode{Type: "Extra", Title: "Interview"},
	})
	choices = MatchCatalogWithOptions(nodes, titles, nil, MatchOptions{NativeDVD: true})
	rows := requireSuggestions(t, BuildSuggestionsWithOptions(titles, nil, 0, choices, BuildOptions{}), 1, 2, 3, 4, 5)
	if rows[4].PlexPath != "Show/Other/Interview.mkv" || rows[4].Selected || rows[5].PlexPath != "" {
		t.Fatalf("wrong DVD bonus suggestions: %+v, %+v", rows[4], rows[5])
	}
}

func TestConfirmedFlatStartPrecedesDiscOneWithinExtrasPool(t *testing.T) {
	nodes := officeSeason5Nodes()
	order := []model.Title{{Number: 1, Seconds: 1298}, {Number: 2, Seconds: 1298}}
	opts := MatchOptions{Season: 5, DiscNumber: 1, ConfirmedStartEp: 17}
	choices := MatchCatalogWithOptions(nodes, order, order, opts)
	got := BuildSuggestionsWithOptions(order, order, 0, choices, BuildOptions{})
	if len(got) != 2 || got[0].Episode != "17" || got[1].Episode != "18" || !got[0].Selected || !got[1].Selected {
		t.Fatalf("expected confirmed start to beat Disc 1 label: %+v", got)
	}
	// These extras narrow the candidate pool to a different disc.
	titles := append(order, model.Title{Number: 3, Seconds: 889}, model.Title{Number: 4, Seconds: 526})
	choices = MatchCatalogWithOptions(nodes, titles, order, opts)
	if len(choices[1]) != 0 || len(choices[2]) != 0 || len(choices[3]) == 0 || len(choices[4]) == 0 {
		t.Fatalf("expected only the corroborated extras: %+v", choices)
	}
}
