package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

func TestCatalogLookupFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Variables map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		switch request.Variables["q"] {
		case "Fail":
			http.Error(w, "down", http.StatusBadGateway)
		case "Miss":
			fmt.Fprint(w, `{"data":{"mediaItems":{"nodes":[]}}}`)
		case "Hit":
			fmt.Fprint(w, `{"data":{"mediaItems":{"nodes":[{"title":"Found"}]}}}`)
		default:
			t.Errorf("unexpected query: %v", request)
		}
	}))
	defer srv.Close()
	client := catalog.NewTheDiscDBClient("")
	client.Endpoint = srv.URL
	svc := New(Config{OutputDir: t.TempDir()}, nil, nil, client, nil)
	defer svc.shutdown()
	for _, scan := range []*model.DiscScan{{GlobalDiscID: "Hit", Label: "Miss"}, {Label: "Miss", AltLabel: "Hit"}} {
		svc.applyCatalog(t.Context(), scan, "  ", 0)
		if scan.CatalogMedia != "Found" {
			t.Errorf("blank override suppressed lookup: %+v", scan)
		}
	}
	for _, tc := range []struct{ name, id, label, alt, source string }{
		{"ID only", "Fail", "", "", "error"},
		{"ID failure then misses", "Fail", "Miss", "", "error"},
		{"alternate failure", "", "Miss", "Fail", "error"},
		{"title failure then miss", "", "Fail", "Miss", "error"},
		{"title recovery", "Fail", "Hit", "", "live"},
		{"alternate recovery", "", "Fail", "Hit", "live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := &model.DiscScan{GlobalDiscID: tc.id, Label: tc.label, AltLabel: tc.alt}
			svc.applyCatalog(t.Context(), scan, "", 0)
			if scan.CatalogSource != tc.source || (tc.source == "error" && !strings.Contains(scan.CatalogError, "502")) ||
				(tc.source == "live" && (scan.CatalogError != "" || scan.CatalogMedia != "Found" || scan.QueryTitle != "Hit")) {
				t.Fatalf("unexpected result: %+v", scan)
			}
		})
	}
}

func TestCatalogSelectsKnownTVMazeYear(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/shows":
			fmt.Fprint(w, `[{"show":{"id":1,"name":"The Office","premiered":"2001-07-09"}},
				{"show":{"id":2,"name":"The Office","premiered":"2005-03-24"}}]`)
		case "/shows/1/episodes":
			t.Error("requested episodes for conflicting premiere year")
			fmt.Fprint(w, `[{"name":"Downsize","season":1,"number":1}]`)
		case "/shows/2/episodes":
			fmt.Fprint(w, `[{"name":"Pilot","season":1,"number":1},{"name":"Diversity Day","season":1,"number":2}]`)
		default:
			t.Errorf("unexpected endpoint: %s", r.URL)
		}
	}))
	defer srv.Close()
	tv := catalog.NewTVMazeClient(t.TempDir())
	tv.BaseURL = srv.URL
	primary := &fakeCatalog{nodes: []catalog.MediaNode{{
		Title: "The Office", Year: 2005, Releases: []catalog.ReleaseNode{{Discs: []catalog.DiscNode{{Titles: []catalog.EntryNode{{
			Duration: "0:00:07", Item: &catalog.ItemNode{Type: "Episode", Season: "1", Episode: "1", Title: "Stub"},
		}}}}}},
	}}}
	svc := New(Config{OutputDir: t.TempDir()}, nil, nil, &catalog.CompositeClient{Primary: primary, Fallback: tv}, nil)
	defer svc.shutdown()
	for _, src := range []string{"tvmaze", "tvmaze-cache"} {
		scan := &model.DiscScan{Label: "The Office S1"}
		svc.applyCatalog(t.Context(), scan, "", 0)
		if scan.CatalogSource != src || len(scan.SeasonEpisodes) != 2 || scan.SeasonEpisodes[0].Title != "Pilot" {
			t.Fatalf("wanted US season 1 from %s: %+v", src, scan)
		}
		srv.Close()
	}
}
