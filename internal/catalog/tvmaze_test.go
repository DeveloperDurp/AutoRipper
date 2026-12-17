package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestTVMazeLookupEpisodesDisambiguatesSeasonAndCaches(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/search/shows":
			if r.URL.Query().Get("q") != "The Office" {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			// Return UK (2 seasons) first, US (5+ seasons) second to verify season selection.
			_, _ = w.Write([]byte(`[
				{"score": 1.2, "show": {"id": 1292, "name": "The Office", "premiered": "2001-07-09"}},
				{"score": 1.1, "show": {"id": 526, "name": "The Office", "premiered": "2005-03-24"}}
			]`))
		case "/shows/1292/episodes":
			_, _ = w.Write([]byte(`[
				{"id": 1, "name": "Downsize", "season": 1, "number": 1},
				{"id": 2, "name": "Merger", "season": 2, "number": 1}
			]`))
		case "/shows/526/episodes":
			_, _ = w.Write([]byte(`[
				{"id": 10, "name": "Broke", "season": 5, "number": 23},
				{"id": 11, "name": "Casual Friday", "season": 5, "number": 24},
				{"id": 12, "name": "Cafe Disco", "season": 5, "number": 25},
				{"id": 13, "name": "Company Picnic", "season": 5, "number": 26}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewTVMazeClient(t.TempDir())
	client.BaseURL = srv.URL

	nodes, src, err := client.LookupEpisodes(context.Background(), "The Office", 5)
	if err != nil || src != "tvmaze" || len(nodes) != 1 {
		t.Fatalf("live TVMaze lookup failed: nodes=%+v src=%q err=%v", nodes, src, err)
	}
	if nodes[0].Title != "The Office" || nodes[0].Year != 2005 {
		t.Fatalf("expected US 2005 The Office, got %+v", nodes[0])
	}
	eps := nodes[0].Releases[0].Discs[0].Titles
	if len(eps) != 4 || eps[0].Item.Title != "Broke" || eps[0].Duration != "" {
		t.Fatalf("unexpected TVMaze episodes: %+v", eps)
	}

	// Verify cache fallback when TVMaze is down.
	fail.Store(true)
	nodes, src, err = client.LookupEpisodes(context.Background(), "The Office", 5)
	if err != nil || src != "tvmaze-cache" || len(nodes) != 1 || nodes[0].Title != "The Office" {
		t.Fatalf("cache fallback failed: nodes=%+v src=%q err=%v", nodes, src, err)
	}
}

func TestTVMazeRejectsUnrelatedFuzzyMatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"score": 0.3, "show": {"id": 99, "name": "Completely Different Show", "premiered": "2020-01-01"}}]`))
	}))
	defer srv.Close()

	client := NewTVMazeClient(t.TempDir())
	client.BaseURL = srv.URL

	nodes, src, err := client.LookupEpisodes(context.Background(), "Obscure Unlisted Title", 1)
	if err != nil || src != "none" || len(nodes) != 0 {
		t.Fatalf("expected empty result for unrelated fuzzy hit, got nodes=%+v src=%q err=%v", nodes, src, err)
	}
}

func TestTVMazeMultiCandidateFailureUsesCacheWithoutCorruption(t *testing.T) {
	var failUS, failUK atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/shows":
			_, _ = w.Write([]byte(`[
				{"score": 1.2, "show": {"id": 1292, "name": "The Office", "premiered": "2001-07-09"}},
				{"score": 1.1, "show": {"id": 526, "name": "The Office", "premiered": "2005-03-24"}}
			]`))
		case "/shows/1292/episodes":
			if failUK.Load() {
				http.Error(w, "uk down", http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`[{"id": 1, "name": "Downsize", "season": 1, "number": 1}]`))
		case "/shows/526/episodes":
			if failUS.Load() {
				http.Error(w, "us down", http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`[{"id": 10, "name": "Broke", "season": 5, "number": 23}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewTVMazeClient(t.TempDir())
	client.BaseURL = srv.URL

	// Prime cache with valid US Season 5.
	nodes, src, err := client.LookupEpisodes(context.Background(), "The Office", 5)
	if err != nil || src != "tvmaze" || len(nodes) != 1 || nodes[0].Year != 2005 {
		t.Fatalf("prime cache failed: nodes=%+v src=%q err=%v", nodes, src, err)
	}

	// Case 1: UK succeeds (no S5) while US fails 502 -> must return cached US S5, NOT overwrite with UK S1!
	failUS.Store(true)
	nodes, src, err = client.LookupEpisodes(context.Background(), "The Office", 5)
	if err != nil || src != "tvmaze-cache" || len(nodes) != 1 || nodes[0].Year != 2005 {
		t.Fatalf("expected cached US S5 on partial outage, got nodes=%+v src=%q err=%v", nodes, src, err)
	}

	// Case 2: Both episode endpoints fail -> must still fall back to cache!
	failUK.Store(true)
	nodes, src, err = client.LookupEpisodes(context.Background(), "The Office", 5)
	if err != nil || src != "tvmaze-cache" || len(nodes) != 1 || nodes[0].Year != 2005 {
		t.Fatalf("expected cached US S5 on full episode outage, got nodes=%+v src=%q err=%v", nodes, src, err)
	}
}
