package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultGotifyPriority is the default Gotify message priority.
const DefaultGotifyPriority = 5

const (
	maxListedFiles     = 10
	maxListedFailures  = 5
	maxFailureEntryLen = 200
)

// Event describes the outcome of a finished disc extraction.
type Event struct {
	Success   bool
	DiscLabel string
	Completed []string
	Skipped   []string
	Failed    []string
	Ejected   bool
	Message   string
}

// Notifier delivers notifications for AutoRipper extraction outcomes.
type Notifier interface {
	Notify(ctx context.Context, ev Event) error
}

// GotifyClient sends push notifications to a Gotify server via POST /message.
type GotifyClient struct {
	endpoint string
	token    string
	priority int
}

var gotifyHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type gotifyPayload struct {
	Title    string `json:"title"`
	Message  string `json:"message"`
	Priority int    `json:"priority"`
}

// ParseGotifyPriority parses an optional Gotify priority string.
// An empty string resolves to DefaultGotifyPriority. Invalid or negative values
// return an error without echoing the raw input.
func ParseGotifyPriority(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultGotifyPriority, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, errors.New("Gotify priority must be an integer >= 0")
	}
	return n, nil
}

// NewGotifyFromConfig builds a GotifyClient from configuration values.
// When both rawURL and token are empty, it returns (nil, nil) so notifications stay disabled.
// Partial configuration or invalid URLs/priorities return an error without echoing the token.
func NewGotifyFromConfig(rawURL, token string, priority int) (*GotifyClient, error) {
	if strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("Gotify token must not contain newline characters")
	}
	rawURL = strings.TrimSpace(rawURL)
	token = strings.TrimSpace(token)
	if rawURL == "" && token == "" {
		return nil, nil
	}
	if rawURL == "" || token == "" {
		return nil, errors.New("both AUTORIPPER_GOTIFY_URL and AUTORIPPER_GOTIFY_TOKEN must be set to enable Gotify notifications")
	}
	if priority < 0 {
		return nil, fmt.Errorf("Gotify priority must be >= 0 (got %d)", priority)
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("invalid Gotify URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("Gotify URL scheme must be http or https")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return nil, errors.New("Gotify URL must include a hostname")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("Gotify URL has an empty port")
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("Gotify URL port must be between 1 and 65535")
		}
	}
	if u.User != nil {
		return nil, errors.New("Gotify URL must not contain embedded credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("Gotify URL must not contain query parameters or fragments")
	}

	// Literal Unicode or spaces cause URL.String to discard RawPath, including
	// escaped slashes. Escape the literals but preserve the validated %XX sequences.
	if u.RawPath != "" && u.EscapedPath() != u.RawPath {
		escaped := (&url.URL{Path: u.RawPath}).EscapedPath()
		u.RawPath = strings.ReplaceAll(escaped, "%25", "%")
	}
	u.ForceQuery = false
	return &GotifyClient{
		endpoint: strings.TrimRight(u.String(), "/") + "/message",
		token:    token,
		priority: priority,
	}, nil
}

// Endpoint returns the validated Gotify message endpoint URL.
func (c *GotifyClient) Endpoint() string {
	return c.endpoint
}

// Priority returns the configured Gotify message priority.
func (c *GotifyClient) Priority() int {
	return c.priority
}

// Notify formats ev and posts it to Gotify's /message endpoint using X-Gotify-Key.
func (c *GotifyClient) Notify(ctx context.Context, ev Event) error {
	title, body := FormatEvent(ev)
	payload, err := json.Marshal(gotifyPayload{
		Title:    title,
		Message:  body,
		Priority: c.priority,
	})
	if err != nil {
		return fmt.Errorf("marshal Gotify payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return errors.New("build Gotify request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Gotify-Key", c.token)

	resp, err := gotifyHTTPClient.Do(req)
	if err != nil {
		return sanitizeHTTPError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Gotify returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func sanitizeHTTPError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if e, ok := err.(*url.Error); ok && e.Timeout() {
		return context.DeadlineExceeded
	}
	// Even nested transport errors can include credentials from a redirect URL.
	return errors.New("Gotify request failed: [REDACTED]")
}

// FormatEvent turns an extraction Event into a concise notification title and body.
func FormatEvent(ev Event) (title, message string) {
	label := strings.TrimSpace(ev.DiscLabel)

	if ev.Success {
		if label != "" {
			title = fmt.Sprintf("AutoRipper: %s complete", label)
		} else {
			title = "AutoRipper: Rip complete"
		}

		var b strings.Builder
		fmt.Fprintf(&b, "Saved %d file(s)", len(ev.Completed))
		if len(ev.Skipped) > 0 {
			fmt.Fprintf(&b, ", skipped %d existing", len(ev.Skipped))
		}
		b.WriteByte('.')
		if ev.Ejected {
			b.WriteString(" Disc ejected.")
		} else {
			b.WriteString(" Disc not ejected.")
		}
		if len(ev.Completed) > 0 {
			b.WriteByte('\n')
			limit := min(len(ev.Completed), maxListedFiles)
			for i := 0; i < limit; i++ {
				fmt.Fprintf(&b, "\n- %s", filepath.Base(ev.Completed[i]))
			}
			if len(ev.Completed) > limit {
				fmt.Fprintf(&b, "\n- ...and %d more", len(ev.Completed)-limit)
			}
		}
		return title, b.String()
	}

	if label != "" {
		title = fmt.Sprintf("AutoRipper: %s failed", label)
	} else {
		title = "AutoRipper: Rip failed"
	}

	var b strings.Builder
	summary := strings.TrimSpace(ev.Message)
	if summary == "" {
		summary = "Extraction failed."
	}
	b.WriteString(summary)

	if len(ev.Completed) > 0 || len(ev.Skipped) > 0 || len(ev.Failed) > 0 {
		var parts []string
		if len(ev.Completed) > 0 {
			parts = append(parts, fmt.Sprintf("saved %d", len(ev.Completed)))
		}
		if len(ev.Skipped) > 0 {
			parts = append(parts, fmt.Sprintf("skipped %d", len(ev.Skipped)))
		}
		if len(ev.Failed) > 0 {
			parts = append(parts, fmt.Sprintf("failed %d", len(ev.Failed)))
		}
		fmt.Fprintf(&b, "\nSummary: %s.", strings.Join(parts, ", "))
	}

	if len(ev.Failed) > 0 {
		limit := min(len(ev.Failed), maxListedFailures)
		for i := 0; i < limit; i++ {
			entry := truncateFailure(strings.TrimSpace(ev.Failed[i]))
			fmt.Fprintf(&b, "\n- %s", entry)
		}
		if len(ev.Failed) > limit {
			fmt.Fprintf(&b, "\n- ...and %d more failure(s)", len(ev.Failed)-limit)
		}
	}
	return title, b.String()
}

func truncateFailure(s string) string {
	runes := []rune(s)
	if len(runes) <= maxFailureEntryLen {
		return s
	}
	return string(runes[:maxFailureEntryLen-3]) + "..."
}
