package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestNewGotifyFromConfig(t *testing.T) {
	t.Run("disabled when both empty", func(t *testing.T) {
		c, err := NewGotifyFromConfig("", "", DefaultGotifyPriority)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if c != nil {
			t.Fatalf("expected nil client, got %+v", c)
		}
	})

	t.Run("partial config returns error without leaking token", func(t *testing.T) {
		secret := "A-super-secret-gotify-token"
		if _, err := NewGotifyFromConfig("https://gotify.example.com", "", 5); err == nil {
			t.Fatal("expected error when token is missing")
		}
		_, err := NewGotifyFromConfig("", secret, 5)
		if err == nil {
			t.Fatal("expected error when URL is missing")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked secret token: %v", err)
		}
	})

	t.Run("invalid URLs and priority rejected", func(t *testing.T) {
		secret := "a-secret-token-123"
		cases := []struct {
			name     string
			url      string
			token    string
			priority int
		}{
			{"ftp scheme", "ftp://gotify.example.com", secret, 5},
			{"file scheme", "file:///etc/passwd", secret, 5},
			{"missing host", "https://", secret, 5},
			{"port without hostname", "http://:8080", secret, 5},
			{"empty port", "https://gotify.example.com:", secret, 5},
			{"port zero", "https://gotify.example.com:0", secret, 5},
			{"port out of range", "https://gotify.example.com:65536", secret, 5},
			{"secret as scheme", secret + "://gotify.example.com", secret, 5},
			{"embedded credentials", "https://user:" + secret + "@gotify.example.com", secret, 5},
			{"query string", "https://gotify.example.com?token=" + secret, secret, 5},
			{"fragment", "https://gotify.example.com#" + secret, secret, 5},
			{"newline in token", "https://gotify.example.com", secret + "\ndef", 5},
			{"leading newline in token", "https://gotify.example.com", "\n" + secret, 5},
			{"trailing newline in token", "https://gotify.example.com", secret + "\n", 5},
			{"trailing carriage return in token", "https://gotify.example.com", secret + "\r", 5},
			{"newline only token", "", "\n", 5},
			{"negative priority", "https://gotify.example.com", secret, -1},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := NewGotifyFromConfig(tc.url, tc.token, tc.priority)
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				if strings.Contains(err.Error(), tc.token) || strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked secret token: %v", err)
				}
			})
		}
	})

	t.Run("normalizes URL and accepts zero priority", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"https://gotify.example.com", "https://gotify.example.com/message"},
			{"https://gotify.example.com/", "https://gotify.example.com/message"},
			{"HTTPS://gotify.example.com/gotify/", "https://gotify.example.com/gotify/message"},
			{"https://gotify.example.com/tenant%2Fone/", "https://gotify.example.com/tenant%2Fone/message"},
			{"https://gotify.example.com/tenant%2Fone/Café %252F", "https://gotify.example.com/tenant%2Fone/Caf%C3%A9%20%252F/message"},
			{"https://gotify.example.com/tenant%2f//?", "https://gotify.example.com/tenant%2f/message"},
			{"http://127.0.0.1:8080/sub", "http://127.0.0.1:8080/sub/message"},
			{"http://[::1]:8080", "http://[::1]:8080/message"},
		}
		for _, tc := range cases {
			c, err := NewGotifyFromConfig(tc.in, "tok123", 0)
			if err != nil {
				t.Fatalf("NewGotifyFromConfig(%q) failed: %v", tc.in, err)
			}
			if c.Endpoint() != tc.want {
				t.Fatalf("Endpoint(%q) = %q, want %q", tc.in, c.Endpoint(), tc.want)
			}
			if c.Priority() != 0 {
				t.Fatalf("Priority() = %d, want 0", c.Priority())
			}
		}
	})
	t.Run("ParseGotifyPriority", func(t *testing.T) {
		if n, err := ParseGotifyPriority(""); err != nil || n != 5 {
			t.Fatalf("empty priority = (%d, %v), want (5, nil)", n, err)
		}
		if n, err := ParseGotifyPriority(" 0 "); err != nil || n != 0 {
			t.Fatalf("zero priority = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := ParseGotifyPriority("8"); err != nil || n != 8 {
			t.Fatalf("priority 8 = (%d, %v), want (8, nil)", n, err)
		}
		for _, bad := range []string{"-1", "not-a-number", "5.5"} {
			_, err := ParseGotifyPriority(bad)
			if err == nil {
				t.Fatalf("expected error for priority %q", bad)
			}
			if strings.Contains(err.Error(), bad) {
				t.Fatalf("error echoed raw invalid priority %q: %v", bad, err)
			}
		}
	})
}

func TestGotifyClientNotifySuccess(t *testing.T) {
	const wantToken = "A-gotify-app-token"
	var (
		gotMethod      string
		gotPath        string
		gotURI         string
		gotContentType string
		gotKeyHeader   string
		gotPayload     map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotURI = r.RequestURI
		gotContentType = r.Header.Get("Content-Type")
		gotKeyHeader = r.Header.Get("X-Gotify-Key")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode payload: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c, err := NewGotifyFromConfig(srv.URL+"/gotify/tenant%2Fone/Café%2f/", wantToken, 7)
	if err != nil {
		t.Fatalf("NewGotifyFromConfig failed: %v", err)
	}

	ev := Event{
		Success:   true,
		DiscLabel: "HOUSE_OF_THE_DRAGON_S3_D2",
		Completed: []string{
			"TV Shows/House of the Dragon/Season 03/House of the Dragon - S03E03 - Rhaenyra Triumphant.mkv",
			"TV Shows/House of the Dragon/Season 03/House of the Dragon - S03E04 - Tumbleton.mkv",
		},
		Ejected: true,
	}
	if err := c.Notify(context.Background(), ev); err != nil {
		t.Fatalf("Notify failed: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/gotify/tenant/one/Café//message" {
		t.Fatalf("unexpected decoded path: %q", gotPath)
	}
	if gotURI != "/gotify/tenant%2Fone/Caf%C3%A9%2f/message" {
		t.Fatalf("expected escaped path without query, got %q", gotURI)
	}
	if gotContentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", gotContentType)
	}
	if gotKeyHeader != wantToken {
		t.Fatalf("X-Gotify-Key = %q, want %q", gotKeyHeader, wantToken)
	}
	if gotPayload["priority"] != float64(7) {
		t.Fatalf("priority = %v, want 7", gotPayload["priority"])
	}
	title, _ := gotPayload["title"].(string)
	message, _ := gotPayload["message"].(string)
	if !strings.Contains(title, "HOUSE_OF_THE_DRAGON_S3_D2") || !strings.Contains(title, "complete") {
		t.Fatalf("unexpected title: %q", title)
	}
	if !strings.Contains(message, "Saved 2 file(s).") || !strings.Contains(message, "Disc ejected.") {
		t.Fatalf("unexpected message: %q", message)
	}
	if !strings.Contains(message, "House of the Dragon - S03E03 - Rhaenyra Triumphant.mkv") {
		t.Fatalf("expected filename in message, got: %q", message)
	}
}

func TestGotifyClientDoesNotFollowRedirects(t *testing.T) {
	const secretToken = "A-secret-redirect-token"
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer redirecting.Close()

	c, err := NewGotifyFromConfig(redirecting.URL, secretToken, 5)
	if err != nil {
		t.Fatalf("NewGotifyFromConfig failed: %v", err)
	}

	err = c.Notify(context.Background(), Event{Success: true, DiscLabel: "TEST"})
	if err == nil {
		t.Fatal("expected error on redirect response")
	}
	if targetHit {
		t.Fatal("client followed redirect and could leak X-Gotify-Key")
	}
	if !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("expected HTTP 302 error, got %v", err)
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("error leaked secret token: %v", err)
	}
}

func TestGotifyClientNon2xxAndTimeoutErrors(t *testing.T) {
	const secretToken = "A-secret-error-token"

	t.Run("malformed redirect does not echo Location", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://user:private-value@example.org/%ZZ")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()

		c, err := NewGotifyFromConfig(srv.URL, secretToken, 5)
		if err != nil {
			t.Fatal(err)
		}
		err = c.Notify(context.Background(), Event{})
		if err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("expected redacted redirect error, got %v", err)
		}
	})

	t.Run("non-2xx does not echo body or token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("invalid token: " + secretToken))
		}))
		defer srv.Close()

		c, err := NewGotifyFromConfig(srv.URL, secretToken, 5)
		if err != nil {
			t.Fatalf("NewGotifyFromConfig failed: %v", err)
		}
		err = c.Notify(context.Background(), Event{Success: true, DiscLabel: "TEST"})
		if err == nil {
			t.Fatal("expected HTTP 401 error")
		}
		if !strings.Contains(err.Error(), "HTTP 401") {
			t.Fatalf("expected HTTP 401 in error, got %v", err)
		}
		if strings.Contains(err.Error(), secretToken) {
			t.Fatalf("error leaked secret token: %v", err)
		}
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(unblock)

		c, err := NewGotifyFromConfig(srv.URL+"/private-prefix", secretToken, 5)
		if err != nil {
			t.Fatalf("NewGotifyFromConfig failed: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err = c.Notify(ctx, Event{Success: true, DiscLabel: "TEST"})
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline error, got %v", err)
		}
		if strings.Contains(err.Error(), "private-prefix") || strings.Contains(err.Error(), secretToken) {
			t.Fatalf("transport error leaked URL or token: %v", err)
		}
		canceled, stop := context.WithCancel(context.Background())
		stop()
		if err := c.Notify(canceled, Event{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	})

	t.Run("sanitizeHTTPError redacts token", func(t *testing.T) {
		err := sanitizeHTTPError(errors.New("transport failed with " + secretToken))
		if strings.Contains(err.Error(), secretToken) {
			t.Fatalf("sanitizeHTTPError leaked token: %v", err)
		}
		if !strings.Contains(err.Error(), "[REDACTED]") {
			t.Fatalf("expected [REDACTED] placeholder, got: %v", err)
		}
	})
}

func TestFormatEvent(t *testing.T) {
	t.Run("success with skipped and truncation", func(t *testing.T) {
		files := make([]string, 12)
		for i := range files {
			files[i] = "TV Shows/Show/Season 01/Show - S01E01.mkv"
		}
		title, msg := FormatEvent(Event{
			Success:   true,
			Completed: files,
			Skipped:   []string{"existing.mkv"},
			Ejected:   false,
		})
		if title != "AutoRipper: Rip complete" {
			t.Fatalf("title = %q, want fallback title", title)
		}
		if !strings.Contains(msg, "Saved 12 file(s), skipped 1 existing.") {
			t.Fatalf("unexpected summary: %q", msg)
		}
		if !strings.Contains(msg, "Disc not ejected.") {
			t.Fatalf("expected negative eject status in message, got: %q", msg)
		}
		if !strings.Contains(msg, "...and 2 more") {
			t.Fatalf("expected file list truncation, got: %q", msg)
		}
	})

	t.Run("failure with counts and multibyte UTF-8 truncation", func(t *testing.T) {
		longErr := strings.Repeat("日本語—", 80)
		title, msg := FormatEvent(Event{
			Success:   false,
			DiscLabel: "DISC_1",
			Completed: []string{"ok.mkv"},
			Failed: []string{
				longErr,
				"fail2",
				"fail3",
				"fail4",
				"fail5",
				"fail6",
			},
			Message: "Finished with 6 failure(s). Completed files are safe.",
		})
		if title != "AutoRipper: DISC_1 failed" {
			t.Fatalf("title = %q", title)
		}
		if !utf8.ValidString(msg) {
			t.Fatalf("truncated failure message produced invalid UTF-8: %q", msg)
		}
		if !strings.Contains(msg, "\n- "+string([]rune(longErr)[:197])+"...\n") {
			t.Fatalf("expected 197 runes and an ellipsis in first failure: %q", msg)
		}
		if !strings.Contains(msg, "Summary: saved 1, failed 6.") {
			t.Fatalf("missing summary counts: %q", msg)
		}
		if !strings.Contains(msg, "...and 1 more failure(s)") {
			t.Fatalf("missing failure list truncation: %q", msg)
		}
	})
}
