package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"
	"testing"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/notify"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string {
		return m[k]
	}
}

func TestParseFlagsDoesNotLeakTokenInHelpOrErrors(t *testing.T) {
	const (
		secret    = "A-SUPER-SECRET-ENV-TOKEN"
		urlSecret = "URL-EMBEDDED-SECRET-777"
		credURL   = "https://user:" + urlSecret + "@gotify.example.com?token=" + urlSecret
	)
	getenv := envMap(map[string]string{
		"AUTORIPPER_GOTIFY_URL":   credURL,
		"AUTORIPPER_GOTIFY_TOKEN": secret,
	})

	t.Run("help output hides env token and raw URL", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := parseFlags([]string{"-help"}, getenv, &stderr)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("expected flag.ErrHelp, got %v", err)
		}
		out := stderr.String()
		if strings.Contains(out, secret) || strings.Contains(out, urlSecret) || strings.Contains(out, "gotify.example.com") {
			t.Fatalf("help output leaked env token or raw URL: %s", out)
		}
	})

	t.Run("invalid flag error hides env token and raw URL", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := parseFlags([]string{"-unknown-flag"}, getenv, &stderr)
		if err == nil || errors.Is(err, flag.ErrHelp) {
			t.Fatalf("expected parse error, got %v", err)
		}
		out := stderr.String()
		if strings.Contains(out, secret) || strings.Contains(out, urlSecret) || strings.Contains(out, "gotify.example.com") {
			t.Fatalf("flag error output leaked env token or raw URL: %s", out)
		}
	})
}

func TestParseFlagsAndConfigureGotifyPrecedenceAndValidation(t *testing.T) {
	t.Run("env fallback and CLI precedence", func(t *testing.T) {
		getenv := envMap(map[string]string{
			"AUTORIPPER_GOTIFY_URL":      "https://gotify.example.com",
			"AUTORIPPER_GOTIFY_TOKEN":    "env-token",
			"AUTORIPPER_GOTIFY_PRIORITY": "7",
		})
		var stderr bytes.Buffer
		cfg, err := parseFlags(nil, getenv, &stderr)
		if err != nil {
			t.Fatalf("parseFlags failed: %v", err)
		}
		if cfg.gotifyToken != "env-token" || cfg.gotifyPriorityRaw != "7" {
			t.Fatalf("unexpected env fallback: %+v", cfg)
		}

		// CLI flags override env values (including explicit empty token to disable).
		cfg, err = parseFlags([]string{"-gotify-token", "cli-token", "-gotify-priority", "3"}, getenv, &stderr)
		if err != nil {
			t.Fatalf("parseFlags with CLI override failed: %v", err)
		}
		if cfg.gotifyToken != "cli-token" || cfg.gotifyPriorityRaw != "3" {
			t.Fatalf("unexpected CLI override: %+v", cfg)
		}

		var logs []string
		n := configureGotify(cfg, func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		})
		gc, ok := n.(*notify.GotifyClient)
		if !ok || gc == nil || gc.Priority() != 3 {
			t.Fatalf("expected configured GotifyClient with priority 3, got %T %+v", n, n)
		}
		for _, line := range logs {
			if strings.Contains(line, "cli-token") {
				t.Fatalf("startup log leaked token: %s", line)
			}
		}
	})

	t.Run("trailing or leading CR/LF in env or CLI token is rejected without leaking", func(t *testing.T) {
		const secret = "A-RAW-NEWLINE-SECRET"
		cases := []struct {
			name   string
			args   []string
			getenv map[string]string
		}{
			{
				name: "trailing newline in env token",
				getenv: map[string]string{
					"AUTORIPPER_GOTIFY_URL":   "https://gotify.example.com",
					"AUTORIPPER_GOTIFY_TOKEN": secret + "\n",
				},
			},
			{
				name: "leading CR in env token",
				getenv: map[string]string{
					"AUTORIPPER_GOTIFY_URL":   "https://gotify.example.com",
					"AUTORIPPER_GOTIFY_TOKEN": "\r" + secret,
				},
			},
			{
				name: "trailing newline in CLI token",
				args: []string{"-gotify-url", "https://gotify.example.com", "-gotify-token", secret + "\n"},
			},
			{
				name: "newline-only env token",
				getenv: map[string]string{
					"AUTORIPPER_GOTIFY_TOKEN": "\n",
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var stderr bytes.Buffer
				cfg, err := parseFlags(tc.args, envMap(tc.getenv), &stderr)
				if err != nil {
					t.Fatalf("parseFlags failed: %v", err)
				}
				var logs []string
				n := configureGotify(cfg, func(format string, args ...any) {
					logs = append(logs, fmt.Sprintf(format, args...))
				})
				if n != nil {
					t.Fatalf("expected Gotify disabled on newline token, got %+v", n)
				}
				if len(logs) == 0 || !strings.Contains(logs[0], "newline") {
					t.Fatalf("expected newline warning, got %v", logs)
				}
				for _, line := range logs {
					if strings.Contains(line, secret) {
						t.Fatalf("warning leaked secret token: %s", line)
					}
				}
			})
		}
	})

	t.Run("invalid priority from env or CLI warns without echoing and disables Gotify", func(t *testing.T) {
		const badValue = "not-a-valid-priority-xyz"
		cases := []struct {
			name   string
			args   []string
			getenv map[string]string
		}{
			{
				name: "invalid env priority",
				getenv: map[string]string{
					"AUTORIPPER_GOTIFY_URL":      "https://gotify.example.com",
					"AUTORIPPER_GOTIFY_TOKEN":    "tok-123",
					"AUTORIPPER_GOTIFY_PRIORITY": badValue,
				},
			},
			{
				name: "invalid CLI priority",
				args: []string{"-gotify-url", "https://gotify.example.com", "-gotify-token", "tok-123", "-gotify-priority", badValue},
			},
			{
				name: "negative CLI priority",
				args: []string{"-gotify-url", "https://gotify.example.com", "-gotify-token", "tok-123", "-gotify-priority", "-5"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var stderr bytes.Buffer
				cfg, err := parseFlags(tc.args, envMap(tc.getenv), &stderr)
				if err != nil {
					t.Fatalf("parseFlags should not fail on invalid gotify priority, got: %v", err)
				}
				var logs []string
				n := configureGotify(cfg, func(format string, args ...any) {
					logs = append(logs, fmt.Sprintf(format, args...))
				})
				if n != nil {
					t.Fatalf("expected Gotify to remain disabled on invalid priority, got %+v", n)
				}
				if len(logs) == 0 || !strings.Contains(logs[0], "Warning: Gotify notifications disabled") {
					t.Fatalf("expected startup warning, got %v", logs)
				}
				for _, line := range logs {
					if strings.Contains(line, badValue) || strings.Contains(line, "tok-123") {
						t.Fatalf("warning echoed sensitive/raw input: %s", line)
					}
				}
			})
		}
	})
}

func TestParseFlagsVersionFlag(t *testing.T) {
	var stderr bytes.Buffer
	cfg, err := parseFlags([]string{"-version"}, envMap(nil), &stderr)
	if err != nil {
		t.Fatalf("parseFlags(-version) failed: %v", err)
	}
	if !cfg.showVersion {
		t.Fatalf("expected showVersion=true, got false")
	}
}

func TestRunBoundedCleanupHonorsContextDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	completed := runBoundedCleanup(ctx, func(_ context.Context) {
		// Simulate a blocked network filesystem syscall ignoring context.
		<-release
	})
	elapsed := time.Since(start)
	if completed {
		t.Fatal("expected runBoundedCleanup to return false on deadline expiry")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("runBoundedCleanup blocked past deadline: elapsed=%v", elapsed)
	}

	if !runBoundedCleanup(context.Background(), func(_ context.Context) {}) {
		t.Fatal("expected runBoundedCleanup to return true when cleanup completes")
	}
}
