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
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MediaNode mirrors TheDiscDB GraphQL response structure.
type MediaNode struct {
	Title    string        `json:"title"`
	Year     int           `json:"year"`
	Releases []ReleaseNode `json:"releases"`
}

type ReleaseNode struct {
	Title string     `json:"title,omitempty"`
	Discs []DiscNode `json:"discs"`
}

type DiscNode struct {
	Name         string      `json:"name,omitempty"`
	GlobalDiscID string      `json:"globalDiscId"`
	Titles       []EntryNode `json:"titles"`
}

type EntryNode struct {
	SourceFile string    `json:"sourceFile"`
	SegmentMap string    `json:"segmentMap"`
	Duration   string    `json:"duration"`
	Size       int64     `json:"size"`
	Item       *ItemNode `json:"item"`
}

type ItemNode struct {
	Type    string `json:"type"`
	Title   string `json:"title"`
	Season  string `json:"season"`
	Episode string `json:"episode"`
}

// Client abstracts catalog lookups (live TheDiscDB + cache, or mocks in tests).
type Client interface {
	Lookup(ctx context.Context, value string, byID bool) (nodes []MediaNode, source string, err error)
}

const defaultEndpoint = "https://thediscdb.com/graphql/"

// TheDiscDBClient queries TheDiscDB GraphQL API with an optional local JSON disk cache.
type TheDiscDBClient struct {
	Endpoint   string
	CacheDir   string
	HTTPClient *http.Client
}

func NewTheDiscDBClient(cacheDir string) *TheDiscDBClient {
	return &TheDiscDBClient{
		Endpoint: defaultEndpoint,
		CacheDir: cacheDir,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (c *TheDiscDBClient) Lookup(ctx context.Context, value string, byID bool) ([]MediaNode, string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, "none", nil
	}
	nodes, err := c.fetchLive(ctx, value, byID)
	if err == nil {
		if len(nodes) > 0 && c.CacheDir != "" {
			if err := writeCache(c.cachePath(value, byID), ".cache-*.tmp", nodes); err != nil {
				log.Printf("Warning: TheDiscDB cache write failed: %v", err)
			}
		}
		return nodes, "live", nil
	}
	if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
		return nil, "error", context.Canceled
	}
	if c.CacheDir != "" {
		if cached := readCache[MediaNode](c.cachePath(value, byID)); len(cached) > 0 {
			return cached, "cache", nil
		}
	}
	return nil, "error", err
}

func (c *TheDiscDBClient) fetchLive(ctx context.Context, value string, byID bool) ([]MediaNode, error) {
	filter := "title:{eq:$q}"
	if byID {
		filter = "releases:{some:{discs:{some:{globalDiscId:{eq:$q}}}}}"
	}
	query := fmt.Sprintf(`query ($q:String!) {
  mediaItems(where:{%s}) { nodes { title year releases { title discs {
    name globalDiscId titles { sourceFile segmentMap duration size
      item { type title season episode }
    }
  } } } }
}`, filter)

	payload, err := json.Marshal(map[string]any{
		"query":     query,
		"variables": map[string]string{"q": value},
	})
	if err != nil {
		return nil, err
	}
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("TheDiscDB returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 12*1024*1024))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data struct {
			MediaItems struct {
				Nodes []MediaNode `json:"nodes"`
			} `json:"mediaItems"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if len(parsed.Errors) > 0 {
		return nil, errors.New(parsed.Errors[0].Message)
	}
	if parsed.Data.MediaItems.Nodes == nil {
		return nil, errors.New("TheDiscDB response missing mediaItems.nodes array")
	}
	return parsed.Data.MediaItems.Nodes, nil
}

func (c *TheDiscDBClient) cachePath(value string, byID bool) string {
	prefix := "title:"
	if byID {
		prefix = "id:"
	}
	sum := sha256.Sum256([]byte(prefix + strings.ToLower(value)))
	return filepath.Join(c.CacheDir, hex.EncodeToString(sum[:16])+".json")
}

func writeCache[T any](path, pattern string, nodes []T) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(nodes)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, pattern)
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

func readCache[T any](path string) []T {
	b, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("Warning: catalog cache read failed: %v", err)
		}
		return nil
	}
	var nodes []T
	if err := json.Unmarshal(b, &nodes); err != nil {
		log.Printf("Warning: invalid catalog cache %q: %v", path, err)
		return nil
	}
	return nodes
}
