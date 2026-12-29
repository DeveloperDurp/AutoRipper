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

func TestConfirmedSubsequenceOverridesDiscOne(t *testing.T) {
	titles, order, opts := officeSeason7Scan()
	opts.DiscNumber, opts.ConfirmedStartEp = 1, 20
	for _, byTitle := range []bool{false, true} {
		if byTitle {
			opts.ConfirmedStartEp = 19 // Leading extra makes the implied positional start unreliable.
			opts.ConfirmedTitleEpisodes = map[int]ConfirmedEpisode{6: {"7", 21, 21}}
			extra := model.Title{Number: 8, Seconds: 1555}
			titles = append(titles, extra)
			order = append([]model.Title{extra}, order...)
		}
		choices := MatchCatalogWithOptions(officeSeason7Nodes(), titles, order, opts)
		requireEpisodeChoices(t, choices, model.RankSubseqLikely+3, 4, "20")
		requireEpisodeChoices(t, choices, model.RankSubseqLikely+3, 6, "21", "22")
	}
}

func dvdEpisodeDisc() ([]MediaNode, []model.Title) {
	titles := []model.Title{{Number: 1, Source: "01", Seconds: 1230}, {Number: 2, Source: "02", Seconds: 1400}, {Number: 3, Source: "03", Seconds: 500}}
	disc := DiscNode{Name: "Disc 4", Titles: []EntryNode{
		{SourceFile: "01", Duration: "0:20:30", Item: &ItemNode{Type: "Episode", Title: "First", Season: "01", Episode: "17"}},
		{SourceFile: "02", Duration: "0:23:20", Item: &ItemNode{Type: "Episode", Title: "Second", Season: "01", Episode: "18"}},
		{SourceFile: "01", Duration: "0:20:30", Item: &ItemNode{Type: "Extra", Title: "Commentary"}},
		{SourceFile: "03", Duration: "0:08:20", Item: &ItemNode{Type: "Extra", Title: "Bonus"}},
	}}
	nodes := []MediaNode{{Title: "Show", Releases: []ReleaseNode{{Discs: []DiscNode{disc}}}}}
	return nodes, titles
}

func TestDVDSourceHonorsHistoryAndPrimaryTitles(t *testing.T) {
	nodes, titles := dvdEpisodeDisc()
	opts := MatchOptions{NativeDVD: true, ConfirmedTitleEpisodes: map[int]ConfirmedEpisode{3: {"1", 19, 19}}}
	ch := MatchCatalogWithOptions(nodes, titles, nil, opts)
	if len(ch[3][model.RankDVDSource]) != 0 {
		t.Errorf("confirmed title became an extra: %v", ch[3])
	}
	requireEpisodeChoices(t, ch, model.RankDVDSource, 1, "17", "18")
	opts.ConfirmedTitleEpisodes[3] = ConfirmedEpisode{"1", 17, 17}
	if ch := MatchCatalogWithOptions(nodes, titles, nil, opts); len(ch[1][model.RankDVDSource]) != 0 {
		t.Fatalf("duplicate ownership: %v", ch)
	}
}

func TestConfirmedDiscOverridesLabel(t *testing.T) {
	nodes, titles := dvdEpisodeDisc()
	for _, native := range []bool{false, true} {
		rank := model.RankDiscRuntime + 2
		if native {
			rank = model.RankDVDSource
		}
		opts := MatchOptions{NativeDVD: native, DiscNumber: 1, ConfirmedTitleEpisodes: map[int]ConfirmedEpisode{3: {"2", 1, 1}}}
		if ch := MatchCatalogWithOptions(nodes, titles, nil, opts); len(ch[1][rank]) > 0 {
			t.Errorf("unrelated confirmation overrode label: %v", ch)
		}
		opts.ConfirmedTitleEpisodes = nil
		opts.ConfirmedStartEp = 17
		requireEpisodeChoices(t, MatchCatalogWithOptions(nodes, titles[:2], nil, opts), rank, 1, "17", "18")
		opts.ConfirmedStartEp = 0
		opts.ConfirmedTitleEpisodes = map[int]ConfirmedEpisode{1: {"1", 17, 17}}
		requireEpisodeChoices(t, MatchCatalogWithOptions(nodes, titles[:2], nil, opts), rank, 1, "17", "18")
	}
}

func TestDVDMovieSegmentAndHistory(t *testing.T) {
	entry := EntryNode{SourceFile: "01", SegmentMap: "A", Duration: "1:30:00", Item: &ItemNode{Type: "MainMovie", Title: "Movie"}}
	nodes := []MediaNode{{Title: "Movie", Releases: []ReleaseNode{{Discs: []DiscNode{{Titles: []EntryNode{entry}}}}}}}
	titles := []model.Title{{Number: 1, Source: "01", Segments: "A", Seconds: 5400}, {Number: 2, Source: "01", Segments: "B", Seconds: 5400}}
	opts := MatchOptions{NativeDVD: true}
	if ch := MatchCatalogWithOptions(nodes, titles, nil, opts); len(ch[1][model.RankDVDSource]) != 1 || len(ch[2][model.RankDVDSource]) != 0 {
		t.Errorf("wrong movie segment: %v", ch)
	}
	opts.ConfirmedTitleEpisodes = map[int]ConfirmedEpisode{1: {"1", 1, 1}}
	if ch := MatchCatalogWithOptions(nodes, titles[:1], nil, opts); len(ch[1][model.RankDVDSource]) != 0 {
		t.Errorf("movie displaced confirmed episode: %v", ch)
	}
}

func TestMetadataSiblingPreservesLocalSpan(t *testing.T) {
	episode := func(num, dur string) EntryNode {
		return EntryNode{Duration: dur, Item: &ItemNode{Type: "Episode", Title: "Ep " + num, Season: "1", Episode: num}}
	}
	nodes := []MediaNode{{Title: "Show", Releases: []ReleaseNode{
		{Discs: []DiscNode{{Titles: []EntryNode{episode("1-2", "0:00:07"), episode("3", "0:22:00")}}}},
		{Discs: []DiscNode{{Titles: []EntryNode{episode("1", ""), episode("2", "")}}}},
	}}}
	order := []model.Title{{Number: 1, Seconds: 2640}, {Number: 2, Seconds: 1320}}
	opts := MatchOptions{DiscNumber: 1}
	requireEpisodeChoices(t, MatchCatalogWithOptions(nodes, order, order, opts), model.RankFlatCorroborated, 1, "1-2", "3")
	nodes[0].Releases[0].Discs[0].Titles = []EntryNode{episode("2", "0:22:00")}
	nodes[0].Releases[1].Title = "Superfan Extended"
	nodes[0].Releases[1].Discs[0].Titles = []EntryNode{episode("1", "")}
	if ch := MatchCatalogWithOptions(nodes, order, order, opts); len(ch[1]) != 0 {
		t.Fatalf("borrowed an alternate cut: %v", ch)
	}

	// A disc with only the alternate release still has its own usable guide.
	nodes[0].Releases = nodes[0].Releases[1:]
	nodes[0].Releases[0].Discs[0].Titles = []EntryNode{episode("1", ""), episode("2", "")}
	requireEpisodeChoices(t, MatchCatalogWithOptions(nodes, order, order, opts), model.RankFlatCorroborated, 1, "1", "2")
}

func TestPrevRunEpisodeIdentity(t *testing.T) {
	order := []model.Title{{Number: 1}}
	candidate := subseqCandidate{season: "1", indices: []int{0}, eps: []epEntry{{epNum: 2, epEnd: 3, match: model.Match{Season: "1", Episode: "2-3"}}}}
	for _, ep := range []string{"02-03", "02", "invalid"} {
		prev := map[int]map[model.Match]struct{}{1: {{Season: "01", Episode: ep}: {}}}
		if conflictsWithPrevRuns(order, candidate, prev) != (ep != "02-03") {
			t.Errorf("wrong conflict for %q", ep)
		}
	}
}

func TestPickerKeepsTimedDuplicate(t *testing.T) {
	item := &ItemNode{Type: "Episode", Season: "1", Episode: "1", Title: "Pilot"}
	entries := []EntryNode{{Item: item}, {Item: item, Duration: "0:22:00"}}
	nodes := []MediaNode{{Title: "Show", Releases: []ReleaseNode{{Discs: []DiscNode{{Titles: entries}}}}}}
	_, eps := ExtractSeasonEpisodes(nodes, 1, "")
	if len(eps) != 1 || eps[0].Seconds != 1320 {
		t.Fatalf("missing runtime: %v", eps)
	}
}
