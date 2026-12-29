package catalog

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	officeSearch = `[
		{"score":1.2,"show":{"id":1292,"name":"The Office","premiered":"2001-07-09"}},
		{"score":1.1,"show":{"id":526,"name":"The Office","premiered":"2005-03-24"}}
	]`
	officeUK = `[{"name":"Downsize","season":1,"number":1},{"name":"Merger","season":2,"number":1}]`
	officeUS = `[
		{"name":"Company Picnic","season":5,"number":26},
		{"name":"Pilot","season":1,"number":1},
		{"name":"Invalid","season":5,"number":0},
		{"name":"Cafe Disco","season":5,"number":25},
		{"name":" ","season":5,"number":27},
		{"name":"Broke","season":5,"number":23},
		{"name":"Casual Friday","season":5,"number":24}
	]`
)

func officeClient(t *testing.T, dir, search, uk, us string) *TVMazeClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/json" {
			t.Errorf("unexpected TVMaze request: %s %s %v", r.Method, r.URL, r.Header)
		}
		var body string
		switch r.URL.Path {
		case "/search/shows":
			if r.URL.Query().Get("q") != "The Office" {
				t.Errorf("unexpected search: %s", r.URL)
			}
			body = search
		case "/shows/1292/episodes":
			body = uk
		case "/shows/526/episodes":
			body = us
		default:
			t.Errorf("unexpected endpoint: %s", r.URL)
		}
		if body == "" {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	client := NewTVMazeClient(dir)
	client.BaseURL = srv.URL
	return client
}

func TestTVMazeLookupEpisodesDisambiguatesSeasonAndCaches(t *testing.T) {
	check := func(t *testing.T, client *TVMazeClient, source string) {
		t.Helper()
		nodes, src, err := client.LookupEpisodes(t.Context(), "The Office", 5)
		if source == "none" {
			if err != nil || src != source || len(nodes) != 0 {
				t.Fatalf("expected miss: nodes=%+v src=%q err=%v", nodes, src, err)
			}
			return
		}
		if err != nil || src != source || len(nodes) != 1 || nodes[0].Title != "The Office" || nodes[0].Year != 2005 {
			t.Fatalf("unexpected result: nodes=%+v src=%q err=%v", nodes, src, err)
		}
		eps := nodes[0].Releases[0].Discs[0].Titles
		want := []string{"Broke", "Casual Friday", "Cafe Disco", "Company Picnic"}
		if len(eps) != len(want) {
			t.Fatalf("unexpected episodes: %+v", eps)
		}
		for i, e := range eps {
			if e.Duration != "" || e.Item == nil || *e.Item != (ItemNode{Type: "Episode", Title: want[i], Season: "5", Episode: strconv.Itoa(23 + i)}) {
				t.Fatalf("episode %d: item=%+v duration=%q", i, e.Item, e.Duration)
			}
		}
	}
	for _, tc := range []struct{ name, search, uk, us, source string }{
		{"partial episode outage", officeSearch, officeUK, "", "tvmaze-cache"},
		{"total episode outage", officeSearch, "", "", "tvmaze-cache"},
		{"search outage", "", officeUK, officeUS, "tvmaze-cache"},
		{"null search", " null ", officeUK, officeUS, "tvmaze-cache"},
		{"null episodes", officeSearch, officeUK, "null", "tvmaze-cache"},
		{"empty search", "[]", officeUK, officeUS, "none"},
		{"empty episodes", officeSearch, officeUK, "[]", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			check(t, officeClient(t, dir, officeSearch, officeUK, officeUS), "tvmaze")
			check(t, officeClient(t, dir, tc.search, tc.uk, tc.us), tc.source)
		})
	}
}

func TestTVMazeRejectsUnrelatedFuzzyMatch(t *testing.T) {
	for _, tc := range []struct{ query, hits, source string }{
		{"บ้านรัก", `[{"show":{"id":2,"name":"บ้านรักเรา"}}]`, "tvmaze"},
		{"ドラゴンボール", `[{"show":{"id":2,"name":"ドラゴンボール改"}}]`, "tvmaze"},
		{"House", `[{"show":{"id":1,"name":"US"}}]`, "none"},
		{"ER", `[{"show":{"id":1,"name":"ER Stories"}}]`, "none"},
		{"Lost", `[{"show":{"id":1,"name":"Lostworld"}}]`, "none"},
		{"宇宙兄弟", `[{"show":{"id":2,"name":"新宇宙兄弟"}}]`, "tvmaze"},
		{"Obscure Unlisted Title", `[{"show":{"id":1,"name":"Completely Different Show"}}]`, "none"},
		{"宇宙兄弟", `[{"show":{"id":1,"name":"Unrelated"}}]`, "none"},
		{"宇宙兄弟", `[{"show":{"id":1,"name":"其他"}},{"show":{"id":2,"name":"宇宙兄弟"}}]`, "tvmaze"},
		{"Office", `[{"show":{"id":1,"name":"..."}}]`, "none"},
		{"...", `[{"show":{"id":1,"name":"Office"}}]`, "none"},
		{"Office", `[{"show":{"id":1,"name":"The Office"}},{"show":{"id":2,"name":"Office"}}]`, "tvmaze"},
		{"The Office", `[{"show":{"id":2,"name":"Office"}},{"show":{"id":1,"name":"The Office Revisited"}}]`, "tvmaze"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			var searches, episodes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/search/shows" {
					searches.Add(1)
					fmt.Fprint(w, tc.hits)
					return
				}
				episodes.Add(1)
				if r.URL.Path != "/shows/2/episodes" {
					t.Errorf("wrong show requested: %s", r.URL)
				}
				fmt.Fprint(w, officeUK)
			}))
			defer srv.Close()
			client := NewTVMazeClient("")
			client.BaseURL = srv.URL
			nodes, src, err := client.LookupEpisodes(t.Context(), tc.query, 1)
			want := 0
			if tc.source == "tvmaze" {
				want = 1
			}
			if err != nil || src != tc.source || len(nodes) != want || int(episodes.Load()) != want || (tc.query != "..." && searches.Load() != 1) {
				t.Fatalf("nodes=%+v src=%q err=%v searches=%d episodes=%d", nodes, src, err, searches.Load(), episodes.Load())
			}
		})
	}
}

func TestTVMazeNamesakesRequireEvidence(t *testing.T) {
	dir := t.TempDir()
	for _, search := range []string{officeSearch, strings.ReplaceAll(officeSearch, "The Office", "Office"), `[
		{"show":{"id":1,"name":"The Office"}},{"show":{"id":2,"name":"The Office"}},
		{"show":{"id":3,"name":"The Office"}},{"show":{"id":4,"name":"The Office"}}]`} {
		client := officeClient(t, dir, search, officeUK, officeUS)
		nodes, src, err := client.LookupEpisodes(t.Context(), "The Office", 1)
		if len(nodes) != 0 || src != "error" || err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Errorf("ambiguous lookup: nodes=%+v src=%q err=%v", nodes, src, err)
		}
	}
	for uk, want := range map[string]string{"": "502", "null": "null"} {
		client := officeClient(t, dir, officeSearch, uk, officeUS)
		nodes, src, err := client.LookupEpisodes(t.Context(), "The Office", 1)
		if len(nodes) != 0 || src != "error" || !errors.Is(err, errAmbiguousTVMaze) || !strings.Contains(err.Error(), want) {
			t.Errorf("incomplete evidence: nodes=%+v src=%q err=%v", nodes, src, err)
		}
	}
}

func TestTVMazeLegacyCacheRequiresMatchingYear(t *testing.T) {
	dir := t.TempDir()
	const legacy = `[{"title":"The Office","year":2001,"releases":[{"title":"TVMaze Episode Guide","discs":[{"titles":[{"item":{"type":"Episode","title":"Downsize","season":"1","episode":"1"}}]}]}]}]`
	if err := os.WriteFile(filepath.Join(dir, "tvmaze-e99df776329e8a959cab695ce5fce98e.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	client := officeClient(t, dir, "", "", "")
	for _, year := range []int{0, 2005, 2001} {
		nodes, src, err := client.LookupEpisodesForYear(t.Context(), "The Office", 1, year)
		if year == 2001 {
			if err != nil || src != "tvmaze-cache" || len(nodes) != 1 || nodes[0].Year != year {
				t.Fatalf("compatible legacy cache: nodes=%+v src=%q err=%v", nodes, src, err)
			}
		} else if err == nil || src != "error" || len(nodes) != 0 {
			t.Fatalf("unverified legacy cache for year %d: nodes=%+v src=%q err=%v", year, nodes, src, err)
		}
	}
}

func TestTVMazePartialNamesakeFailureRejectsWarmCache(t *testing.T) {
	dir := t.TempDir()
	onlyUS := `[{"show":{"id":526,"name":"The Office","premiered":"2005-03-24"}}]`
	client := officeClient(t, dir, onlyUS, officeUK, officeUS)
	nodes, src, err := client.LookupEpisodes(t.Context(), "The Office", 1)
	if err != nil || src != "tvmaze" || len(nodes) != 1 || nodes[0].Year != 2005 {
		t.Fatalf("prime US guide: nodes=%+v src=%q err=%v", nodes, src, err)
	}
	client = officeClient(t, dir, officeSearch, officeUK, "")
	nodes, src, err = client.LookupEpisodes(t.Context(), "The Office", 1)
	if len(nodes) != 0 || src != "error" || err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "502") {
		t.Fatalf("conflicting live and offline guides: nodes=%+v src=%q err=%v", nodes, src, err)
	}
}

func TestTVMazeKeepYearlessAndYearSpecificCaches(t *testing.T) {
	dir := t.TempDir()
	live := officeClient(t, dir, officeSearch, officeUK, officeUS)
	offline := officeClient(t, dir, "", "", "")
	for _, step := range []struct {
		client *TVMazeClient
		source string
	}{{live, "tvmaze"}, {offline, "tvmaze-cache"}} {
		for _, tc := range []struct{ season, year, want int }{{5, 0, 2005}, {5, 2005, 2005}, {1, 2001, 2001}, {1, 2005, 2005}} {
			nodes, src, err := step.client.LookupEpisodesForYear(t.Context(), "The Office", tc.season, tc.year)
			if err != nil || src != step.source || len(nodes) != 1 || nodes[0].Year != tc.want {
				t.Errorf("season %d year %d: nodes=%+v src=%q err=%v", tc.season, tc.year, nodes, src, err)
			}
		}
	}
}

func TestTVMazeYearBeforeTitlePrecedence(t *testing.T) {
	search := strings.Replace(officeSearch, `"The Office","premiered":"2005`, `"The Office (US)","premiered":"2005`, 1)
	client := officeClient(t, "", search, officeUK, officeUS)
	nodes, src, err := client.LookupEpisodesForYear(t.Context(), "The Office", 1, 2005)
	if err != nil || src != "tvmaze" || len(nodes) != 1 || nodes[0].Year != 2005 || nodes[0].Title != "The Office (US)" {
		t.Fatalf("year-compatible hit: nodes=%+v src=%q err=%v", nodes, src, err)
	}
}

func TestTVMazeUnicodeDoesNotChangePrimaryReleaseComparison(t *testing.T) {
	if !sameShowIdentity("Cowboy Bebop", 1998, false, "Cowboy Bebop (カウボーイビバップ)", 1998, false) {
		t.Fatal("primary release with localized suffix lost its sibling match")
	}
}
