package main

import (
	"context"
	"flag"
	"log"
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
	"gitlab.durp.info/durfy/apps/autoripper/internal/plex"
	"gitlab.durp.info/durfy/apps/autoripper/internal/service"
	"gitlab.durp.info/durfy/apps/autoripper/internal/web"
)

func envStr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

func main() {
	home, _ := os.UserHomeDir()
	defaultOut := envStr("AUTORIPPER_OUTPUT", filepath.Join(home, "Videos"))
	defaultCache := envStr("AUTORIPPER_CACHE", filepath.Join(home, ".cache", "autoripper", "thediscdb"))

	addr := flag.String("addr", envStr("AUTORIPPER_ADDR", ":8080"), "HTTP listen address")
	allowedHosts := flag.String("allowed-hosts", envStr("AUTORIPPER_ALLOWED_HOSTS", ""), "Comma-separated extra trusted Host names (in addition to IPs, localhost, and OS hostname)")
	outputDir := flag.String("output", defaultOut, "Plex output root directory")
	stagingDir := flag.String("staging", envStr("AUTORIPPER_STAGING", ""), "Temporary staging directory for MakeMKV (defaults to output)")
	drivePath := flag.String("drive", envStr("AUTORIPPER_DRIVE", ""), "Optional optical drive path (e.g. /dev/sr0); auto-detects if empty")
	cacheDir := flag.String("cache", defaultCache, "Local cache directory for TheDiscDB responses")
	autoScan := flag.Bool("auto-scan", envBool("AUTORIPPER_AUTO_SCAN", true), "Automatically scan discs when inserted")
	autoEject := flag.Bool("auto-eject", envBool("AUTORIPPER_AUTO_EJECT", true), "Automatically eject the disc after a successful extraction")
	poll := flag.Duration("poll", envDuration("AUTORIPPER_POLL", 3*time.Second), "Optical drive polling interval")
	flag.Parse()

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
	cat := catalog.NewTheDiscDBClient(*cacheDir)
	ver := plex.FFProbeVerifier{}

	svc := service.New(service.Config{
		OutputDir:    *outputDir,
		StagingDir:   *stagingDir,
		RequestedDev: *drivePath,
		AutoScan:     *autoScan,
		AutoEject:    *autoEject,
		PollInterval: *poll,
	}, dm, mk, cat, ver)

	go svc.StartWatcher(ctx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           web.NewServer(svc, *allowedHosts),
		ReadHeaderTimeout: 10 * time.Second,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		svc.BeginShutdown()
		_ = srv.Shutdown(shutCtx)
		if err := svc.WaitWorkers(shutCtx); err != nil {
			log.Printf("Warning: timed out waiting for background workers during shutdown: %v", err)
		}
	}()

	log.Printf("AutoRipper listening on http://%s (output=%s, auto-scan=%v, auto-eject=%v)",
		*addr, *outputDir, *autoScan, *autoEject)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		stop()
		<-shutdownDone
		log.Fatalf("server error: %v", err)
	}
	<-shutdownDone
}
