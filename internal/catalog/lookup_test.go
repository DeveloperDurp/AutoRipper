package catalog

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const discDBResult = `{"data":{"mediaItems":{"nodes":[{"title":"The Office","year":2005}]}}}`

func discDBClient(t *testing.T, dir, body string) *TheDiscDBClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	c := NewTheDiscDBClient(dir)
	c.Endpoint = srv.URL
	return c
}

func TestDiscDBResponseShape(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		body, source string
		count        int
	}{
		{discDBResult, "live", 1},
		{`{}`, "cache", 1},
		{`{"data":{"mediaItems":{"nodes":null}}}`, "cache", 1},
		{`{"data":{"mediaItems":{"nodes":[]}}}`, "live", 0},
	} {
		nodes, src, err := discDBClient(t, dir, tc.body).Lookup(t.Context(), "The Office", false)
		if err != nil || src != tc.source || len(nodes) != tc.count || (tc.count > 0 && nodes[0].Year != 2005) {
			t.Fatalf("%s: nodes=%+v src=%q err=%v", tc.body, nodes, src, err)
		}
	}
	_, src, err := discDBClient(t, "", "{}").Lookup(t.Context(), "The Office", false)
	if err == nil || src != "error" {
		t.Fatalf("missing nodes without cache: src=%q err=%v", src, err)
	}
}

func TestCatalogReportsCacheWriteFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logs)
	check := func(nodes []MediaNode, src string, err error, live, provider string) {
		t.Helper()
		if err != nil || src != live || len(nodes) != 1 || nodes[0].Year != 2005 || !strings.Contains(logs.String(), provider) || !strings.Contains(logs.String(), dir) {
			t.Errorf("nodes=%+v src=%q err=%v log=%q", nodes, src, err, logs.String())
		}
		logs.Reset()
	}
	nodes, src, err := discDBClient(t, dir, discDBResult).Lookup(t.Context(), "The Office", false)
	check(nodes, src, err, "live", "TheDiscDB")
	nodes, src, err = officeClient(t, dir, officeSearch, officeUK, officeUS).LookupEpisodes(t.Context(), "The Office", 5)
	check(nodes, src, err, "tvmaze", "TVMaze")
}
