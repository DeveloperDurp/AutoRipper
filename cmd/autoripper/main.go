package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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

func parseFlags(args []string, getenv func(string) string, stderr io.Writer) (cliConfig, error) {
	var defaultOut, defaultCache string
	home, _ := os.UserHomeDir()
	if filepath.IsAbs(home) {
		defaultOut = filepath.Join(home, "Videos")
		defaultCache = filepath.Join(home, ".cache", "autoripper", "thediscdb")
	}

	fs := flag.NewFlagSet("autoripper", flag.ContinueOnError)
	// The flag package can echo a malformed argument, including an inline token.
	fs.SetOutput(io.Discard)

	showVersion := fs.Bool("version", false, "Print application version and exit")
	addr := fs.String("addr", envStr(getenv, "AUTORIPPER_ADDR", ":8080"), "HTTP listen address")
	allowedHosts := fs.String("allowed-hosts", envStr(getenv, "AUTORIPPER_ALLOWED_HOSTS", ""), "Comma-separated extra trusted Host names (in addition to IPs, localhost, and OS hostname)")
	outputDir := fs.String("output", envStr(getenv, "AUTORIPPER_OUTPUT", defaultOut), "Plex output root directory")
	stagingDir := fs.String("staging", envStr(getenv, "AUTORIPPER_STAGING", ""), "Temporary staging directory for MakeMKV (defaults to output)")
	drivePath := fs.String("drive", envStr(getenv, "AUTORIPPER_DRIVE", ""), "Optional optical drive path (e.g. /dev/sr0); auto-detects if empty")
	cacheDir := fs.String("cache", envStr(getenv, "AUTORIPPER_CACHE", defaultCache), "Local cache directory for TheDiscDB responses")
	autoScan := fs.Bool("auto-scan", true, "Automatically scan discs when inserted")
	autoEject := fs.Bool("auto-eject", true, "Automatically eject the disc after a successful extraction")
	poll := fs.Duration("poll", 3*time.Second, "Optical drive polling interval")
	// Keep displayed defaults empty for Gotify flags so PrintDefaults never leaks tokens or credential-bearing URLs.
	gotifyURL := fs.String("gotify-url", "", "Optional Gotify server base URL for rip completion notifications (env: AUTORIPPER_GOTIFY_URL)")
	gotifyToken := fs.String("gotify-token", "", "Optional Gotify application token (env: AUTORIPPER_GOTIFY_TOKEN)")
	gotifyPriority := fs.String("gotify-priority", "", "Gotify notification priority (>= 0, default 5; env: AUTORIPPER_GOTIFY_PRIORITY)")
	*gotifyURL = strings.TrimSpace(getenv("AUTORIPPER_GOTIFY_URL"))
	*gotifyToken = getenv("AUTORIPPER_GOTIFY_TOKEN") // Preserve CR/LF for validation.
	*gotifyPriority = strings.TrimSpace(getenv("AUTORIPPER_GOTIFY_PRIORITY"))

	if err := fs.Parse(args); err != nil {
		fs.SetOutput(stderr)
		if err != flag.ErrHelp {
			if strings.Contains(strings.ToLower(err.Error()), "gotify") {
				err = errors.New("invalid Gotify flag or argument")
			}
			fmt.Fprintln(stderr, err)
		}
		fs.Usage()
		return cliConfig{}, err
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if !*showVersion {
		applyBool := func(name, key string, dst *bool) {
			if v := strings.TrimSpace(getenv(key)); !explicit[name] && v != "" {
				if b, err := strconv.ParseBool(v); err == nil {
					*dst = b
				} else {
					fmt.Fprintf(stderr, "Warning: invalid %s, using default\n", key)
				}
			}
		}
		applyBool("auto-scan", "AUTORIPPER_AUTO_SCAN", autoScan)
		applyBool("auto-eject", "AUTORIPPER_AUTO_EJECT", autoEject)
		if v := strings.TrimSpace(getenv("AUTORIPPER_POLL")); !explicit["poll"] && v != "" {
			if d, err := time.ParseDuration(v); err == nil && d > 0 {
				*poll = d
			} else {
				fmt.Fprintln(stderr, "Warning: invalid AUTORIPPER_POLL, using default")
			}
		}
	}
	if !*showVersion && !filepath.IsAbs(home) {
		// An explicit -cache= disables caching. Empty output would fall back to HOME again.
		cacheSet := *cacheDir != "" || explicit["cache"]
		if strings.TrimSpace(*outputDir) == "" || !cacheSet {
			err := errors.New("set an absolute HOME or specify both -output and -cache")
			fmt.Fprintln(stderr, err)
			return cliConfig{}, err
		}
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
		gotifyURL:         *gotifyURL,
		gotifyToken:       *gotifyToken,
		gotifyPriorityRaw: *gotifyPriority,
	}, nil
}

func configureGotify(cfg cliConfig, logf func(string, ...any)) notify.Notifier {
	priority, prioErr := notify.ParseGotifyPriority(cfg.gotifyPriorityRaw)
	if prioErr != nil {
		logf("Warning: Gotify notifications disabled: %v", prioErr)
		return nil
	}
	gc, err := notify.NewGotifyFromConfig(cfg.gotifyURL, cfg.gotifyToken, priority)
	if err != nil {
		logf("Warning: Gotify notifications disabled: %v", err)
		return nil
	}
	if gc == nil {
		return nil
	}
	logf("Configured Gotify notifications (priority=%d)", gc.Priority())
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

	dm := &drive.LinuxManager{}
	mk := &makemkv.ExecRunner{ConfigDir: mkvCfgDir}
	cat := &catalog.CompositeClient{
		Primary:  catalog.NewTheDiscDBClient(cfg.cacheDir),
		Fallback: catalog.NewTVMazeClient(cfg.cacheDir),
	}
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

	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		log.Fatalf("server error: %v", err)
	}
	removed, errs := svc.CleanupStaleStaging()
	if removed > 0 {
		log.Printf("Cleaned up %d leftover staging director(y/ies)", removed)
	}
	for _, cleanErr := range errs {
		log.Printf("Warning: leftover staging cleanup failed: %v", cleanErr)
	}

	go svc.StartWatcher(ctx)

	srv := &http.Server{
		Handler:           web.NewServer(svc, cfg.allowedHosts),
		ReadHeaderTimeout: 10 * time.Second,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		shutdown(shutCtx, svc, srv.Shutdown)
	}()

	log.Printf("AutoRipper %s listening on http://%s (output=%s, auto-scan=%v, auto-eject=%v)",
		appVersion, ln.Addr(), cfg.outputDir, cfg.autoScan, cfg.autoEject)
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		stop()
		<-shutdownDone
		log.Fatalf("server error: %v", err)
	}
	<-shutdownDone
}

func shutdown(ctx context.Context, svc *service.Service, stopHTTP func(context.Context) error) {
	httpDone := make(chan error, 1)
	go func() { httpDone <- stopHTTP(ctx) }()
	if err := svc.ShutdownContext(ctx); err != nil {
		log.Printf("Warning: background workers or staging cleanup did not finish cleanly during shutdown: %v", err)
	}
	if err := <-httpDone; err != nil {
		log.Printf("Warning: HTTP shutdown failed: %v", err)
	}
}
