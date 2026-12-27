package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"strings"
	"testing"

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
		"AUTORIPPER_GOTIFY_URL":      credURL,
		"AUTORIPPER_GOTIFY_TOKEN":    secret,
		"AUTORIPPER_GOTIFY_PRIORITY": "priority-" + secret,
	})

	t.Run("help output hides env token and raw URL", func(t *testing.T) {
		t.Setenv("HOME", "")
		var stderr bytes.Buffer
		_, err := parseFlags([]string{"-help"}, getenv, &stderr)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("expected flag.ErrHelp, got %v", err)
		}
		out := stderr.String()
		if strings.Contains(out, secret) || strings.Contains(out, urlSecret) || strings.Contains(out, "gotify.example.com") {
			t.Fatalf("help output leaked env token or raw URL: %s", out)
		}
		if strings.Contains(out, "Videos") || strings.Contains(out, ".cache/") {
			t.Fatalf("unresolved defaults in help: %s", out)
		}
	})

	t.Run("invalid flag error hides env token and raw URL", func(t *testing.T) {
		var stderr bytes.Buffer
		_, err := parseFlags([]string{"-gotify-url", credURL, "-gotify-token", secret, "-unknown-flag"}, getenv, &stderr)
		if err == nil || errors.Is(err, flag.ErrHelp) {
			t.Fatalf("expected parse error, got %v", err)
		}
		out := stderr.String()
		if strings.Contains(out, secret) || strings.Contains(out, urlSecret) || strings.Contains(out, "gotify.example.com") {
			t.Fatalf("flag error output leaked env token or raw URL: %s", out)
		}
	})

	for _, arg := range []string{"---gotify-token=" + secret, "---gotify-url=" + credURL} {
		var stderr bytes.Buffer
		_, err := parseFlags([]string{arg}, getenv, &stderr)
		if err == nil || errors.Is(err, flag.ErrHelp) || stderr.Len() == 0 {
			t.Fatal("expected a diagnostic for malformed Gotify flag")
		}
		out := stderr.String() + err.Error()
		if strings.Contains(out, secret) || strings.Contains(out, urlSecret) {
			t.Fatal("malformed flag diagnostic exposed Gotify credentials")
		}
	}
}

func TestParseFlagsAndConfigureGotifyPrecedenceAndValidation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Run("env fallback and CLI precedence", func(t *testing.T) {
		getenv := envMap(map[string]string{
			"AUTORIPPER_GOTIFY_URL":      "https://gotify.example.com/private-prefix",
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
			if strings.Contains(line, "cli-token") || strings.Contains(line, "private-prefix") {
				t.Fatalf("startup log leaked token or URL path: %s", line)
			}
		}

		cfg, err = parseFlags([]string{"-gotify-token="}, getenv, &stderr)
		if err != nil || cfg.gotifyToken != "" || cfg.gotifyURL == "" {
			t.Fatalf("expected only token cleared, parse error: %v", err)
		}
		if configureGotify(cfg, t.Logf) != nil {
			t.Fatal("empty token should disable notifications")
		}
		cfg, err = parseFlags([]string{"-gotify-url=", "-gotify-token=", "-gotify-priority="}, getenv, &stderr)
		if err != nil || cfg.gotifyURL != "" || cfg.gotifyToken != "" || cfg.gotifyPriorityRaw != "" {
			t.Fatalf("expected empty overrides, parse error: %v", err)
		}
		if configureGotify(cfg, t.Errorf) != nil {
			t.Fatal("empty configuration should silently disable notifications")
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
					"AUTORIPPER_GOTIFY_TOKEN":    "\n",
					"AUTORIPPER_GOTIFY_PRIORITY": "invalid",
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
			{
				name: "invalid priority without credentials",
				args: []string{"-gotify-priority", badValue},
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
				if len(logs) == 0 || !strings.Contains(logs[0], "Warning: Gotify notifications disabled") || !strings.Contains(logs[0], "priority") {
					t.Fatalf("expected startup warning, got %v", logs)
				}
				for _, line := range logs {
					if strings.Contains(line, badValue) || strings.Contains(line, "-5") || strings.Contains(line, "tok-123") {
						t.Fatalf("warning echoed sensitive/raw input: %s", line)
					}
				}
			})
		}
	})
}

func TestParseFlagsVersionFlag(t *testing.T) {
	t.Setenv("HOME", "")
	var stderr bytes.Buffer
	cfg, err := parseFlags([]string{"-version"}, envMap(nil), &stderr)
	if err != nil {
		t.Fatalf("parseFlags(-version) failed: %v", err)
	}
	if !cfg.showVersion {
		t.Fatalf("expected showVersion=true, got false")
	}
}

func TestParseFlagsDirectoryDefaults(t *testing.T) {
	t.Setenv("HOME", "/home/ripper")
	var stderr bytes.Buffer
	cfg, err := parseFlags(nil, envMap(nil), &stderr)
	if err != nil || cfg.outputDir != "/home/ripper/Videos" || cfg.cacheDir != "/home/ripper/.cache/autoripper/thediscdb" {
		t.Fatalf("home defaults = %q, %q, %v", cfg.outputDir, cfg.cacheDir, err)
	}
	for _, home := range []string{"", "relative"} {
		t.Setenv("HOME", home)
		for _, args := range [][]string{nil, {"-output=/media"}, {"-cache=/state"}, {"-output=", "-cache=/state"}} {
			stderr.Reset()
			if _, err := parseFlags(args, envMap(nil), &stderr); err == nil || !strings.Contains(stderr.String(), "HOME") {
				t.Errorf("HOME=%q args=%q: expected directory error, got %v, %q", home, args, err, stderr.String())
			}
		}
	}
	t.Setenv("HOME", "")
	getenv := envMap(map[string]string{"AUTORIPPER_OUTPUT": "/output", "AUTORIPPER_CACHE": "/state/cache"})
	if cfg, err := parseFlags(nil, getenv, &stderr); err != nil || cfg.outputDir != "/output" || cfg.cacheDir != "/state/cache" {
		t.Fatalf("environment overrides = %q, %q, %v", cfg.outputDir, cfg.cacheDir, err)
	}
	if cfg, err := parseFlags([]string{"-output=media", "-cache="}, envMap(nil), &stderr); err != nil || cfg.outputDir != "media" || cfg.cacheDir != "" {
		t.Fatalf("flag overrides = %q, %q, %v", cfg.outputDir, cfg.cacheDir, err)
	}
}
