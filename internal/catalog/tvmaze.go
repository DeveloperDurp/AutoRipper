package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultTVMazeBaseURL = "https://api.tvmaze.com"
	maxTVMazeBodyBytes   = 4 * 1024 * 1024
	maxTVMazeCandidates  = 3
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
	return LookupEpisodesForYear(ctx, c.Fallback, title, season, 0)
}

func (c *CompositeClient) LookupEpisodesForYear(ctx context.Context, title string, season, year int) ([]MediaNode, string, error) {
	return LookupEpisodesForYear(ctx, c.Fallback, title, season, year)
}

// LookupEpisodesForYear lets a provider use year evidence before selecting and caching a guide.
// Older providers are filtered after lookup as before.
func LookupEpisodesForYear(ctx context.Context, provider EpisodeLookup, title string, season, year int) ([]MediaNode, string, error) {
	if provider == nil {
		return nil, "none", nil
	}
	if p, ok := provider.(interface {
		LookupEpisodesForYear(context.Context, string, int, int) ([]MediaNode, string, error)
	}); ok {
		return p.LookupEpisodesForYear(ctx, title, season, year)
	}
	nodes, src, err := provider.LookupEpisodes(ctx, title, season)
	if err != nil || year == 0 {
		return nodes, src, err
	}
	var compatible []MediaNode
	for _, n := range nodes {
		if n.Year == 0 || n.Year == year {
			compatible = append(compatible, n)
		}
	}
	return compatible, src, nil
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
	Show tvmazeShow `json:"show"`
}

type tvmazeShow struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Premiered string `json:"premiered"`
}

type tvmazeEpisode struct {
	Name   string `json:"name"`
	Season int    `json:"season"`
	Number int    `json:"number"`
}

// LookupEpisodes fetches episode titles for title (optionally filtered/selected for season > 0)
// from TVMaze, falling back to local cache on network/HTTP errors.
func (c *TVMazeClient) LookupEpisodes(ctx context.Context, title string, season int) ([]MediaNode, string, error) {
	return c.LookupEpisodesForYear(ctx, title, season, 0)
}

var errAmbiguousTVMaze = errors.New("ambiguous TVMaze episode guides")

// Legacy entries and guides chosen by year alone cannot resolve a yearless lookup.
type tvmazeCachedGuide struct {
	MediaNode
	Unique bool `json:"tvmazeUnique,omitempty"`
}

func (g tvmazeCachedGuide) matches(query string, season, year int) bool {
	if (year == 0 && !g.Unique) || (year > 0 && year != g.Year) {
		return false
	}
	return plausibleTVMazeTitle(query, normalizeTVMazeTitle(g.Title)) && HasSeasonEpisodes([]MediaNode{g.MediaNode}, season)
}

func (c *TVMazeClient) LookupEpisodesForYear(ctx context.Context, title string, season, year int) ([]MediaNode, string, error) {
	title = strings.TrimSpace(title)
	query := normalizeTVMazeTitle(title)
	if query == "" {
		return nil, "none", nil
	}
	node, err := c.fetchLive(ctx, title, query, season, year)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			return nil, "error", context.Canceled
		}
		if c.CacheDir != "" && !errors.Is(err, errAmbiguousTVMaze) {
			cached := readCache[tvmazeCachedGuide](c.cachePath(title, season, year))
			if year > 0 && len(cached) == 0 {
				// The original title/season key can still supply a confirmed year match.
				cached = readCache[tvmazeCachedGuide](c.cachePath(title, season, 0))
			}
			if len(cached) == 1 && cached[0].matches(query, season, year) {
				return []MediaNode{cached[0].MediaNode}, "tvmaze-cache", nil
			}
		}
		return nil, "error", err
	}
	if node == nil {
		return nil, "none", nil
	}
	if c.CacheDir != "" {
		cache := []tvmazeCachedGuide{{MediaNode: *node, Unique: year == 0}}
		if err := writeCache(c.cachePath(title, season, year), ".tvmaze-cache-*.tmp", cache); err != nil {
			log.Printf("Warning: TVMaze cache write failed: %v", err)
		}
	}
	return []MediaNode{*node}, "tvmaze", nil
}

// Keep Unicode for TVMaze search without changing how primary releases are grouped.
func normalizeTVMazeTitle(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !(unicode.IsMark(r) && unicode.Is(unicode.Thai, r))
	}), " ")
}

func plausibleTVMazeTitle(query, name string) bool {
	if query == name {
		return name != ""
	}
	if len(query) > len(name) {
		query, name = name, query
	}
	if utf8.RuneCountInString(query) < 3 || utf8.RuneCountInString(name) < 3 {
		return false
	}
	// These scripts do not require spaces between words.
	if strings.IndexFunc(query, func(r rune) bool {
		// The Japanese prolonged sound mark belongs to the Common script.
		return r != 'ー' && !unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai)
	}) == -1 {
		return strings.Contains(name, query)
	}
	return strings.Contains(" "+name+" ", " "+query+" ")
}

func (show tvmazeShow) year() int {
	if len(show.Premiered) < 4 {
		return 0
	}
	year, _ := strconv.Atoi(show.Premiered[:4])
	return year
}

func (c *TVMazeClient) fetchLive(ctx context.Context, title, query string, season, year int) (*MediaNode, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = defaultTVMazeBaseURL
	}

	searchURL := base + "/search/shows?q=" + url.QueryEscape(title)
	var hits []tvmazeSearchHit
	if err := c.getJSON(ctx, searchURL, &hits); err != nil {
		return nil, err
	}
	// Keep the first plausible title and its namesakes until an exact title takes precedence.
	var candidates []tvmazeShow
	var selected string
	for _, hit := range hits {
		show := hit.Show
		name := normalizeTVMazeTitle(show.Name)
		if show.ID <= 0 || !plausibleTVMazeTitle(query, name) {
			continue
		}
		if year > 0 && show.year() != year {
			continue
		}
		if name == query && selected != query {
			selected, candidates = query, nil
		}
		if selected == "" {
			selected = name
		}
		if name == selected && len(candidates) <= maxTVMazeCandidates {
			candidates = append(candidates, show)
		}
	}
	// A fourth namesake prevents a unique choice within the episode request limit.
	if len(candidates) > maxTVMazeCandidates {
		return nil, errAmbiguousTVMaze
	}

	// A missing season rules out a namesake. A failed request cannot.
	var match *MediaNode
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
		if match != nil {
			return nil, errAmbiguousTVMaze
		}
		match = node
	}
	if lastErr != nil {
		if match != nil {
			return nil, errors.Join(errAmbiguousTVMaze, lastErr)
		}
		return nil, lastErr
	}
	return match, nil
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
	return &MediaNode{
		Title: strings.TrimSpace(show.Name),
		Year:  show.year(),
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
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return errors.New("TVMaze returned null instead of an array")
	}
	return json.Unmarshal(body, dst)
}

func (c *TVMazeClient) cachePath(title string, season, year int) string {
	key := fmt.Sprintf("tvmaze:%s:s%d", strings.ToLower(strings.TrimSpace(title)), season)
	if year > 0 {
		key += fmt.Sprintf(":y%d", year)
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.CacheDir, "tvmaze-"+hex.EncodeToString(sum[:16])+".json")
}
