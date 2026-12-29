package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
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
		if !strings.Contains(out, "-gotify-url") || !strings.Contains(out, "-gotify-token") {
			t.Fatalf("missing Gotify usage: %s", out)
		}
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
		if !strings.Contains(out, "flag provided but not defined: -unknown-flag") {
			t.Fatalf("missing unknown flag diagnostic: %s", out)
		}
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
		if len(logs) == 0 || logs[0] != "Configured Gotify notifications (priority=3)" {
			t.Fatalf("missing startup confirmation: %v", logs)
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

	const (
		secret   = "A-RAW-NEWLINE-SECRET"
		badValue = "not-a-valid-priority-xyz"
		url      = "https://gotify.example.com"
	)
	for _, tc := range []struct {
		name, warn string
		args       []string
		env        map[string]string
	}{
		{"trailing newline in env token", "newline", nil, map[string]string{"AUTORIPPER_GOTIFY_URL": url, "AUTORIPPER_GOTIFY_TOKEN": secret + "\n"}},
		{"leading CR in env token", "newline", nil, map[string]string{"AUTORIPPER_GOTIFY_URL": url, "AUTORIPPER_GOTIFY_TOKEN": "\r" + secret}},
		{"trailing newline in CLI token", "newline", []string{"-gotify-url", url, "-gotify-token", secret + "\n"}, nil},
		{"newline-only env token", "newline", nil, map[string]string{"AUTORIPPER_GOTIFY_TOKEN": "\n"}},
		{"invalid env priority", "priority", nil, map[string]string{"AUTORIPPER_GOTIFY_URL": url, "AUTORIPPER_GOTIFY_TOKEN": "tok-123", "AUTORIPPER_GOTIFY_PRIORITY": badValue}},
		{"invalid CLI priority", "priority", []string{"-gotify-url", url, "-gotify-token", "tok-123", "-gotify-priority", badValue}, nil},
		{"negative CLI priority", "priority", []string{"-gotify-url", url, "-gotify-token", "tok-123", "-gotify-priority", "-5"}, nil},
		{"invalid priority without credentials", "priority", []string{"-gotify-priority", badValue}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			cfg, err := parseFlags(tc.args, envMap(tc.env), &stderr)
			if err != nil {
				t.Fatalf("parseFlags failed: %v", err)
			}
			var logs []string
			n := configureGotify(cfg, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
			if n != nil {
				t.Fatal("expected Gotify disabled")
			}
			if len(logs) == 0 || !strings.Contains(logs[0], "Warning: Gotify notifications disabled") || !strings.Contains(logs[0], tc.warn) {
				t.Fatalf("expected %s warning, got %v", tc.warn, logs)
			}
			output := stderr.String() + strings.Join(logs, "\n")
			for _, sensitive := range []string{secret, badValue, "-5", "tok-123"} {
				if strings.Contains(output, sensitive) {
					t.Fatal("diagnostic echoed sensitive or raw input")
				}
			}
		})
	}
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

func TestBindFailureDoesNotAnnounceStartup(t *testing.T) {
	if addr := os.Getenv("AUTORIPPER_TEST_BUSY_ADDR"); addr != "" {
		os.Args = []string{"autoripper", "-addr", addr, "-drive", "/dev/null"}
		main()
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBindFailureDoesNotAnnounceStartup$")
	cmd.Env = []string{"HOME=" + t.TempDir(), "AUTORIPPER_TEST_BUSY_ADDR=" + ln.Addr().String()}
	out, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("address already in use")) || bytes.Contains(out, []byte("listening on")) {
		t.Fatalf("expected only a bind failure, got %v: %s", err, out)
	}
}

func TestEnvFlagWarnings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var stderr bytes.Buffer
	cfg, err := parseFlags(nil, envMap(map[string]string{"AUTORIPPER_AUTO_SCAN": " false ", "AUTORIPPER_AUTO_EJECT": "0", "AUTORIPPER_POLL": " 2s "}), &stderr)
	if err != nil || cfg.autoScan || cfg.autoEject || cfg.poll != 2*time.Second || stderr.Len() != 0 {
		t.Fatalf("valid settings: %+v %v %s", cfg, err, stderr.String())
	}
	env := map[string]string{"AUTORIPPER_AUTO_SCAN": "bad-value", "AUTORIPPER_AUTO_EJECT": "bad-value", "AUTORIPPER_POLL": "bad-value"}
	for _, poll := range []string{"bad-value", "0s", "-1s"} {
		env["AUTORIPPER_POLL"] = poll
		stderr.Reset()
		cfg, err := parseFlags(nil, envMap(env), &stderr)
		if err != nil || !cfg.autoScan || !cfg.autoEject || cfg.poll != 3*time.Second || strings.Contains(stderr.String(), "bad-value") {
			t.Fatalf("defaults: %+v %v %s", cfg, err, stderr.String())
		}
		for key := range env {
			if !strings.Contains(stderr.String(), key) {
				t.Errorf("missing warning for %s: %s", key, stderr.String())
			}
		}
	}
	for _, args := range [][]string{{"-version"}, {"-help"}, {"-auto-scan=false", "-auto-eject=false", "-poll=2s"}} {
		stderr.Reset()
		cfg, err := parseFlags(args, envMap(env), &stderr)
		var wantErr error
		if args[0] == "-help" {
			wantErr = flag.ErrHelp
		}
		if err != wantErr || strings.Contains(stderr.String(), "Warning:") || strings.Contains(stderr.String(), "bad-value") {
			t.Fatalf("%v: %v %s", args, err, stderr.String())
		}
		if args[0] == "-auto-scan=false" && (cfg.autoScan || cfg.autoEject || cfg.poll != 2*time.Second) {
			t.Fatalf("override: %+v", cfg)
		}
	}
}
