package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTVMazeBaseURL = "https://api.tvmaze.com"
	maxTVMazeBodyBytes   = 4 * 1024 * 1024
)

// EpisodeLookup is an optional fallback interface for fetching TV episode lists
// when the primary disc catalog has no entries for a show or season.
type EpisodeLookup interface {
	LookupEpisodes(ctx context.Context, title string, season int) (nodes []MediaNode, source string, err error)
}

// CompositeClient delegates primary disc lookups to Primary (TheDiscDB) and
// optionally exposes Fallback (TVMaze) through EpisodeLookup.
type CompositeClient struct {
	Primary  Client
	Fallback EpisodeLookup
}

func NewCompositeClient(primary Client, fallback EpisodeLookup) *CompositeClient {
	return &CompositeClient{
		Primary:  primary,
		Fallback: fallback,
	}
}

func (c *CompositeClient) Lookup(ctx context.Context, value string, byID bool) ([]MediaNode, string, error) {
	if c.Primary == nil {
		return nil, "none", nil
	}
	return c.Primary.Lookup(ctx, value, byID)
}

func (c *CompositeClient) LookupEpisodes(ctx context.Context, title string, season int) ([]MediaNode, string, error) {
	if c.Fallback == nil {
		return nil, "none", nil
	}
	return c.Fallback.LookupEpisodes(ctx, title, season)
}

// TVMazeClient queries the public TVMaze API (no API key required) with an optional local disk cache.
// Episodes returned by TVMaze carry empty Duration because TVMaze only provides broadcast slot minutes,
// not exact disc runtimes; they are used for metadata-only Play All / picker assistance.
type TVMazeClient struct {
	BaseURL    string
	CacheDir   string
	HTTPClient *http.Client
}

func NewTVMazeClient(cacheDir string) *TVMazeClient {
	return &TVMazeClient{
		BaseURL:  defaultTVMazeBaseURL,
		CacheDir: cacheDir,
		HTTPClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

type tvmazeSearchHit struct {
	Score float64    `json:"score"`
	Show  tvmazeShow `json:"show"`
}

type tvmazeShow struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Premiered string `json:"premiered"`
}

type tvmazeEpisode struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Season int    `json:"season"`
	Number int    `json:"number"`
}

// LookupEpisodes fetches episode titles for title (optionally filtered/selected for season > 0)
// from TVMaze, falling back to local cache on network/HTTP errors.
func (c *TVMazeClient) LookupEpisodes(ctx context.Context, title string, season int) ([]MediaNode, string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, "none", nil
	}
	nodes, err := c.fetchLive(ctx, title, season)
	if err == nil {
		if len(nodes) > 0 && c.CacheDir != "" {
			_ = c.writeCache(title, season, nodes)
		}
		if len(nodes) == 0 {
			return nil, "none", nil
		}
		return nodes, "tvmaze", nil
	}
	if c.CacheDir != "" {
		if cached, ok := c.readCache(title, season); ok {
			return cached, "tvmaze-cache", nil
		}
	}
	return nil, "error", err
}

func (c *TVMazeClient) fetchLive(ctx context.Context, title string, season int) ([]MediaNode, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = defaultTVMazeBaseURL
	}

	searchURL := base + "/search/shows?q=" + url.QueryEscape(title)
	var hits []tvmazeSearchHit
	if err := c.getJSON(ctx, searchURL, &hits); err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, nil
	}

	// Filter to plausible matches: exact case-insensitive title match first, otherwise top hit if close.
	var candidates []tvmazeShow
	lowerQuery := normalizeTitleCompare(title)
	for _, h := range hits {
		if h.Show.ID <= 0 || strings.TrimSpace(h.Show.Name) == "" {
			continue
		}
		if normalizeTitleCompare(h.Show.Name) == lowerQuery {
			candidates = append(candidates, h.Show)
		}
		if len(candidates) >= 3 {
			break
		}
	}
	if len(candidates) == 0 {
		// Fall back to the top-ranked search result only when its normalized name starts with
		// or contains the query (avoids wildly unrelated TVMaze fuzzy matches).
		for _, h := range hits {
			if h.Show.ID <= 0 || strings.TrimSpace(h.Show.Name) == "" {
				continue
			}
			normName := normalizeTitleCompare(h.Show.Name)
			if strings.Contains(normName, lowerQuery) || strings.Contains(lowerQuery, normName) {
				candidates = append(candidates, h.Show)
				break
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	// Fetch episodes for candidate shows. When season > 0, require the candidate to actually have
	// episodes in that season (never cache unrelated seasons under a season-specific key), and
	// propagate fetch errors so offline cache fallback still triggers if any candidate fails.
	var lastErr error
	for _, show := range candidates {
		epURL := fmt.Sprintf("%s/shows/%d/episodes", base, show.ID)
		var eps []tvmazeEpisode
		if err := c.getJSON(ctx, epURL, &eps); err != nil {
			lastErr = err
			continue
		}
		node := buildTVMazeMediaNode(show, eps, season)
		if node == nil {
			continue
		}
		return []MediaNode{*node}, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

func buildTVMazeMediaNode(show tvmazeShow, eps []tvmazeEpisode, wantSeason int) *MediaNode {
	var filtered []tvmazeEpisode
	for _, e := range eps {
		if e.Season <= 0 || e.Number <= 0 || strings.TrimSpace(e.Name) == "" {
			continue
		}
		if wantSeason > 0 && e.Season != wantSeason {
			continue
		}
		filtered = append(filtered, e)
	}
	if len(filtered) == 0 {
		return nil
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Season != filtered[j].Season {
			return filtered[i].Season < filtered[j].Season
		}
		return filtered[i].Number < filtered[j].Number
	})

	entries := make([]EntryNode, 0, len(filtered))
	for _, e := range filtered {
		entries = append(entries, EntryNode{
			Item: &ItemNode{
				Type:    "Episode",
				Title:   strings.TrimSpace(e.Name),
				Season:  strconv.Itoa(e.Season),
				Episode: strconv.Itoa(e.Number),
			},
		})
	}
	year := 0
	if len(show.Premiered) >= 4 {
		year, _ = strconv.Atoi(show.Premiered[:4])
	}
	return &MediaNode{
		Title: strings.TrimSpace(show.Name),
		Year:  year,
		Releases: []ReleaseNode{{
			Title: "TVMaze Episode Guide",
			Discs: []DiscNode{{
				Name:   "Episode List",
				Titles: entries,
			}},
		}},
	}
}

func normalizeTitleCompare(s string) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func (c *TVMazeClient) getJSON(ctx context.Context, rawURL string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("TVMaze returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTVMazeBodyBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, dst)
}

func (c *TVMazeClient) cachePath(title string, season int) string {
	key := fmt.Sprintf("tvmaze:%s:s%d", strings.ToLower(strings.TrimSpace(title)), season)
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.CacheDir, "tvmaze-"+hex.EncodeToString(sum[:16])+".json")
}

func (c *TVMazeClient) writeCache(title string, season int, nodes []MediaNode) error {
	if err := os.MkdirAll(c.CacheDir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(nodes)
	if err != nil {
		return err
	}
	path := c.cachePath(title, season)
	f, err := os.CreateTemp(c.CacheDir, ".tvmaze-cache-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (c *TVMazeClient) readCache(title string, season int) ([]MediaNode, bool) {
	b, err := os.ReadFile(c.cachePath(title, season))
	if err != nil {
		return nil, false
	}
	var nodes []MediaNode
	if err := json.Unmarshal(b, &nodes); err != nil {
		return nil, false
	}
	return nodes, true
}
