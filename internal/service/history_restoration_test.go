package service

import (
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestHistoryReplacementClearsStaleRanking(t *testing.T) {
	item := model.ExtractItem{TitleNumber: 1, Kind: "Episode", Media: "Show", Season: "1", Episode: "2", EpisodeTitle: "Confirmed"}
	hist := &discRipHistory{confirmedByTitle: map[int]confirmedTitle{1: {item: item}}}
	for _, prev := range []model.Suggestion{
		{PlayAllIndex: 1, PlayAllCount: 3, Confidence: "ambiguous", ConfidenceRank: model.RankDVDSource, Ambiguous: []model.Match{{Episode: "1"}, {Episode: "3"}}},
		{Confidence: "possible", EpisodeHint: true},
	} {
		prev.Title.Number = 1
		scan := &model.DiscScan{Suggestions: []model.Suggestion{prev}}
		applyDiscHistoryToSuggestions(scan, hist, "", "", 0)
		s := scan.Suggestions[0]
		if s.Episode != "2" || !s.FromDiscHistory || s.Selected || s.Confidence != "possible" || s.ConfidenceRank != 0 || len(s.Ambiguous) != 0 || s.EpisodeHint {
			t.Fatalf("expected unranked history mapping, got %+v", s)
		}
		if s.PlayAllIndex != prev.PlayAllIndex || s.PlayAllCount != prev.PlayAllCount {
			t.Fatalf("lost Play All position: %+v", s)
		}
	}
}

func TestConflictingHistoryStillCapsLibraryAndExcludesDirectSpans(t *testing.T) {
	titles := []model.Title{{Number: 1}, {Number: 2}, {Number: 3}}
	hist := &discRipHistory{confirmedByTitle: make(map[int]confirmedTitle)}
	for i, ep := range []string{"6", "5", "1-2"} {
		hist.confirmedByTitle[i+1] = confirmedTitle{item: model.ExtractItem{TitleNumber: i + 1, Kind: "Episode", Media: "Show", Season: "1", Episode: ep}}
	}
	// Play All implies starts 6 and 4. A separate title owns E01-E02.
	existing := map[int]bool{1: true, 2: true, 3: true, 4: true, 7: true, 10: true}
	confirmed, forShow := confirmedTitleEpisodesForDisc(hist, &model.DiscScan{Titles: titles}, "Show", "", 1)
	got, start := filterExistingEpisodesForDisc(existing, hist, titles[:2], "Show", "", 1, forShow)
	if start != 0 || len(confirmed) != 3 || len(got) != 1 || !got[3] {
		t.Fatalf("expected only E03 and no reliable start, got %v start %d confirmed %v", got, start, confirmed)
	}
}

func TestHistoryPreservesUnchangedMovieRank(t *testing.T) {
	item := model.ExtractItem{TitleNumber: 1, Kind: "MainMovie", Media: "Movie"}
	hist := &discRipHistory{confirmedByTitle: map[int]confirmedTitle{1: {item: item}}}
	for _, tc := range []struct {
		media, confidence string
		rank              int
	}{
		{"Movie", "possible", model.RankMovieRuntime},
		{"Different", "possible", 0},
		{"Movie", "ambiguous", 0},
	} {
		scan := &model.DiscScan{Suggestions: []model.Suggestion{{
			Title: model.Title{Number: 1}, Kind: "MainMovie", Media: tc.media, Confidence: tc.confidence, ConfidenceRank: model.RankMovieRuntime,
		}}}
		applyDiscHistoryToSuggestions(scan, hist, "", "", 0)
		s := scan.Suggestions[0]
		if s.ConfidenceRank != tc.rank || s.Media != item.Media || !s.FromDiscHistory || s.Selected || s.StatusLabel != "Movie [previous mapping on this disc]" {
			t.Fatalf("restored %s %s, want rank %d, got %+v", tc.confidence, tc.media, tc.rank, s)
		}
	}
}

func TestEditedShowHistoryDoesNotAdvanceOrExcludeCatalogLibrary(t *testing.T) {
	titles := []model.Title{{Number: 1}, {Number: 2}}
	scan := &model.DiscScan{Titles: titles, QueryTitle: "Show"}
	item := model.ExtractItem{TitleNumber: 1, Kind: "Episode", Media: "Edited Show", Season: "1", Episode: "2"}
	hist := &discRipHistory{confirmedByTitle: map[int]confirmedTitle{1: {item: item}}}
	existing := map[int]bool{2: true, 4: true}
	confirmed, forShow := confirmedTitleEpisodesForDisc(hist, scan, "Show", "", 0)
	got, start := filterExistingEpisodesForDisc(existing, hist, titles, "Show", scan.QueryTitle, 1, forShow)
	if start != 0 || !got[2] || !got[4] || confirmed[1].EpStart != 2 {
		t.Fatalf("expected runtime ownership only, got %v start %d confirmed %v", got, start, confirmed)
	}
}

func TestHistoryPreservesAmbiguousBonusPath(t *testing.T) {
	item := model.ExtractItem{TitleNumber: 1, Kind: "Episode", Media: "Show", Season: "1", Episode: "2"}
	hist := &discRipHistory{confirmedByTitle: map[int]confirmedTitle{1: {item: item}}}
	scan := &model.DiscScan{Suggestions: []model.Suggestion{{
		Title: model.Title{Number: 1}, Kind: "Extra", Confidence: "ambiguous", PlexPath: "Show/Other/Reel.mkv",
	}}}
	applyDiscHistoryToSuggestions(scan, hist, "", "", 0)
	if got := scan.Suggestions[0]; got.FromDiscHistory || got.Kind != "Extra" || got.PlexPath != "Show/Other/Reel.mkv" {
		t.Fatalf("history replaced a matched bonus: %+v", got)
	}
}
