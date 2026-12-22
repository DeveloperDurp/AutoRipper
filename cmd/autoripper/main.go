package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/drive"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/notify"
	"gitlab.durp.info/durfy/apps/autoripper/internal/plex"
	"gitlab.durp.info/durfy/apps/autoripper/internal/service"
	"gitlab.durp.info/durfy/apps/autoripper/internal/version"
	"gitlab.durp.info/durfy/apps/autoripper/internal/web"
)

type cliConfig struct {
	showVersion       bool
	addr              string
	allowedHosts      string
	outputDir         string
	stagingDir        string
	drivePath         string
	cacheDir          string
	autoScan          bool
	autoEject         bool
	poll              time.Duration
	gotifyURL         string
	gotifyToken       string
	gotifyPriorityRaw string
}

func envStr(getenv func(string) string, key, fallback string) string {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(getenv func(string) string, key string, fallback bool) bool {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func envDuration(getenv func(string) string, key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

func parseFlags(args []string, getenv func(string) string, stderr io.Writer) (cliConfig, error) {
	home, _ := os.UserHomeDir()
	defaultOut := envStr(getenv, "AUTORIPPER_OUTPUT", filepath.Join(home, "Videos"))
	defaultCache := envStr(getenv, "AUTORIPPER_CACHE", filepath.Join(home, ".cache", "autoripper", "thediscdb"))

	fs := flag.NewFlagSet("autoripper", flag.ContinueOnError)
	fs.SetOutput(stderr)

	showVersion := fs.Bool("version", false, "Print application version and exit")
	addr := fs.String("addr", envStr(getenv, "AUTORIPPER_ADDR", ":8080"), "HTTP listen address")
	allowedHosts := fs.String("allowed-hosts", envStr(getenv, "AUTORIPPER_ALLOWED_HOSTS", ""), "Comma-separated extra trusted Host names (in addition to IPs, localhost, and OS hostname)")
	outputDir := fs.String("output", defaultOut, "Plex output root directory")
	stagingDir := fs.String("staging", envStr(getenv, "AUTORIPPER_STAGING", ""), "Temporary staging directory for MakeMKV (defaults to output)")
	drivePath := fs.String("drive", envStr(getenv, "AUTORIPPER_DRIVE", ""), "Optional optical drive path (e.g. /dev/sr0); auto-detects if empty")
	cacheDir := fs.String("cache", defaultCache, "Local cache directory for TheDiscDB responses")
	autoScan := fs.Bool("auto-scan", envBool(getenv, "AUTORIPPER_AUTO_SCAN", true), "Automatically scan discs when inserted")
	autoEject := fs.Bool("auto-eject", envBool(getenv, "AUTORIPPER_AUTO_EJECT", true), "Automatically eject the disc after a successful extraction")
	poll := fs.Duration("poll", envDuration(getenv, "AUTORIPPER_POLL", 3*time.Second), "Optical drive polling interval")
	// Keep displayed defaults empty for Gotify flags so PrintDefaults never leaks tokens or credential-bearing URLs.
	gotifyURL := fs.String("gotify-url", "", "Optional Gotify server base URL for rip completion notifications (env: AUTORIPPER_GOTIFY_URL)")
	gotifyToken := fs.String("gotify-token", "", "Optional Gotify application token (env: AUTORIPPER_GOTIFY_TOKEN)")
	gotifyPriority := fs.String("gotify-priority", "", "Gotify notification priority (>= 0, default 5; env: AUTORIPPER_GOTIFY_PRIORITY)")

	if err := fs.Parse(args); err != nil {
		return cliConfig{}, err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	effectiveURL := *gotifyURL
	if !visited["gotify-url"] {
		effectiveURL = envStr(getenv, "AUTORIPPER_GOTIFY_URL", "")
	}
	effectiveToken := *gotifyToken
	if !visited["gotify-token"] {
		// Preserve raw value without trimming so leading/trailing CR/LF characters are explicitly rejected.
		effectiveToken = getenv("AUTORIPPER_GOTIFY_TOKEN")
	}
	effectivePriority := *gotifyPriority
	if !visited["gotify-priority"] {
		effectivePriority = strings.TrimSpace(getenv("AUTORIPPER_GOTIFY_PRIORITY"))
	}

	return cliConfig{
		showVersion:       *showVersion,
		addr:              *addr,
		allowedHosts:      *allowedHosts,
		outputDir:         *outputDir,
		stagingDir:        *stagingDir,
		drivePath:         *drivePath,
		cacheDir:          *cacheDir,
		autoScan:          *autoScan,
		autoEject:         *autoEject,
		poll:              *poll,
		gotifyURL:         effectiveURL,
		gotifyToken:       effectiveToken,
		gotifyPriorityRaw: effectivePriority,
	}, nil
}

func configureGotify(cfg cliConfig, logf func(string, ...any)) notify.Notifier {
	if strings.ContainsAny(cfg.gotifyToken, "\r\n") {
		logf("Warning: Gotify notifications disabled: Gotify token must not contain newline characters")
		return nil
	}
	urlSet := strings.TrimSpace(cfg.gotifyURL) != ""
	tokenSet := strings.TrimSpace(cfg.gotifyToken) != ""
	priority, prioErr := notify.ParseGotifyPriority(cfg.gotifyPriorityRaw)
	if !urlSet && !tokenSet {
		if prioErr != nil {
			logf("Warning: Gotify notifications disabled: %v", prioErr)
		}
		return nil
	}
	if prioErr != nil {
		logf("Warning: Gotify notifications disabled: %v", prioErr)
		return nil
	}
	gc, err := notify.NewGotifyFromConfig(cfg.gotifyURL, cfg.gotifyToken, priority)
	if err != nil {
		logf("Warning: Gotify notifications disabled: %v", err)
		return nil
	}
	if gc != nil {
		logf("Configured Gotify notifications (%s, priority=%d)", gc.Endpoint(), gc.Priority())
	}
	return gc
}

func main() {
	cfg, err := parseFlags(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}

	appVersion := version.Current()
	if cfg.showVersion {
		fmt.Println(appVersion)
		return
	}

	mkvKey := os.Getenv("MAKEMKV_KEY")
	mkvSDFStop := os.Getenv("MAKEMKV_SDF_STOP")
	mkvCfgDir := os.Getenv("MAKEMKV_CONFIG_DIR")
	if changed, err := makemkv.ConfigureSettings(makemkv.SettingsOptions{
		ConfigDir: mkvCfgDir,
		Key:       mkvKey,
		SDFStop:   mkvSDFStop,
	}); err != nil {
		log.Fatalf("failed to configure MakeMKV settings: %v", err)
	} else if changed {
		if strings.TrimSpace(mkvKey) != "" {
			log.Printf("Configured MakeMKV license key from MAKEMKV_KEY")
		}
		if strings.TrimSpace(mkvSDFStop) != "" {
			log.Printf("Configured MakeMKV sdf_Stop from MAKEMKV_SDF_STOP")
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dm := drive.NewLinuxManager()
	mk := makemkv.NewExecRunner()
	mk.ConfigDir = mkvCfgDir
	cat := catalog.NewCompositeClient(
		catalog.NewTheDiscDBClient(cfg.cacheDir),
		catalog.NewTVMazeClient(cfg.cacheDir),
	)
	ver := plex.FFProbeVerifier{}
	notifier := configureGotify(cfg, log.Printf)

	svc := service.New(service.Config{
		Version:      appVersion,
		OutputDir:    cfg.outputDir,
		StagingDir:   cfg.stagingDir,
		RequestedDev: cfg.drivePath,
		AutoScan:     cfg.autoScan,
		AutoEject:    cfg.autoEject,
		PollInterval: cfg.poll,
		Notifier:     notifier,
	}, dm, mk, cat, ver)

	if removed, errs := svc.CleanupStaleStaging(); removed > 0 || len(errs) > 0 {
		if removed > 0 {
			log.Printf("Cleaned up %d leftover staging director(y/ies)", removed)
		}
		for _, cleanErr := range errs {
			log.Printf("Warning: leftover staging cleanup failed: %v", cleanErr)
		}
	}

	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		svc.StartWatcher(ctx)
	}()

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           web.NewServer(svc, cfg.allowedHosts),
		ReadHeaderTimeout: 10 * time.Second,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		svc.BeginShutdown()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = srv.Shutdown(shutCtx)
		}()
		go func() {
			defer wg.Done()
			if err := svc.WaitWorkers(shutCtx); err != nil {
				log.Printf("Warning: timed out waiting for background workers during shutdown: %v", err)
			}
			select {
			case <-watcherDone:
			case <-shutCtx.Done():
			}
			if !runBoundedCleanup(shutCtx, func(ctx context.Context) {
				svc.RetryPendingCleanupsContext(ctx)
			}) {
				log.Printf("Warning: timed out waiting for final staging cleanup during shutdown")
			}
		}()
		wg.Wait()
	}()

	log.Printf("AutoRipper %s listening on http://%s (output=%s, auto-scan=%v, auto-eject=%v)",
		appVersion, cfg.addr, cfg.outputDir, cfg.autoScan, cfg.autoEject)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		stop()
		<-shutdownDone
		log.Fatalf("server error: %v", err)
	}
	<-shutdownDone
}

func runBoundedCleanup(ctx context.Context, fn func(context.Context)) bool {
	if ctx.Err() != nil {
		return false
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(ctx)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}
