package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/catalog"
	"gitlab.durp.info/durfy/apps/autoripper/internal/drive"
	"gitlab.durp.info/durfy/apps/autoripper/internal/dvd"
	"gitlab.durp.info/durfy/apps/autoripper/internal/makemkv"
	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
	"gitlab.durp.info/durfy/apps/autoripper/internal/notify"
	"gitlab.durp.info/durfy/apps/autoripper/internal/plex"
	"gitlab.durp.info/durfy/apps/autoripper/internal/version"
)

const (
	notifyTimeout      = 10 * time.Second
	maxDiscHistoryKeys = 64
)

type confirmedTitle struct {
	item      model.ExtractItem
	nativeDVD bool
	source    string
	seconds   int
}

// discRipHistory remembers episodes extracted from a specific physical disc so
// rescanning (or cleaning and reinserting) the same disc after a partial failure
// never treats this disc's own completed files as a prior disc and increments
// suggested episode numbers.
type discRipHistory struct {
	rippedByShow     map[string]map[int]bool
	confirmedByTitle map[int]confirmedTitle
}

// Config configures the Autoripper service.
type Config struct {
	Version      string
	OutputDir    string
	StagingDir   string // Optional staging root (defaults to OutputDir; useful for MakeMKV Flatpak).
	RequestedDev string
	AutoScan     bool
	AutoEject    bool
	PollInterval time.Duration
	Notifier     notify.Notifier
}

// DVDReader abstracts reading DVD IFO titles from a device for testability.
type DVDReader func(dev string) ([]model.Title, error)

// Service coordinates disc detection, scanning, catalog matching, extraction, and live SSE state.
type Service struct {
	cfg      Config
	drives   drive.Manager
	mkv      makemkv.Runner
	catalog  catalog.Client
	verifier plex.Verifier
	readDVD  DVDReader

	mu            sync.RWMutex
	baseCtx       context.Context
	baseCancel    context.CancelFunc
	shuttingDown  bool
	workers       sync.WaitGroup
	state         model.AppState
	lastSeenKey   string // device + "|" + fsuuid + "|" + fslabel (with diskseq fallback when fsuuid is empty)
	scanSeq       uint64
	activeOpID    uint64
	cancelledOpID uint64
	activeCancel  context.CancelFunc
	subscribers   map[chan model.AppState]struct{}
	dvdAliases    map[string][]int
	discHistory   map[string]*discRipHistory

	activeStaging     map[string]struct{}
	retryStaleStaging atomic.Bool
	cleanupMu         sync.Mutex
	removeStagingFn   func(string) error
	isStagingInUseFn  func(string) bool
}

func (s *Service) nextScanIDLocked() string {
	s.scanSeq++
	return fmt.Sprintf("%s-%d", s.state.InstanceID, s.scanSeq)
}

func New(cfg Config, dm drive.Manager, mk makemkv.Runner, cat catalog.Client, ver plex.Verifier) *Service {
	cfg.Version = strings.TrimSpace(cfg.Version)
	if cfg.Version == "" {
		cfg.Version = version.Current()
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 3 * time.Second
	}
	if cfg.OutputDir == "" {
		home, _ := os.UserHomeDir()
		cfg.OutputDir = filepath.Join(home, "Videos")
	}
	cfg.OutputDir = filepath.Clean(cfg.OutputDir)
	if cfg.StagingDir == "" {
		cfg.StagingDir = cfg.OutputDir
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Service{
		cfg:         cfg,
		drives:      dm,
		mkv:         mk,
		catalog:     cat,
		verifier:    ver,
		readDVD:     dvd.ReadTitlesFromDevice,
		baseCtx:     baseCtx,
		baseCancel:  baseCancel,
		subscribers: make(map[chan model.AppState]struct{}),
		discHistory: make(map[string]*discRipHistory),
		state: model.AppState{
			Version:    cfg.Version,
			InstanceID: rand.Text(),
			Revision:   1,
			Phase:      "idle",
			Message:    "Waiting for a disc...",
			OutputDir:  cfg.OutputDir,
			AutoScan:   cfg.AutoScan,
			AutoEject:  cfg.AutoEject,
			DrivePath:  cfg.RequestedDev,
			UpdatedAt:  time.Now().Format(time.RFC3339),
		},
	}
	return s
}

// OutputDir returns the configured destination for published media.
func (s *Service) OutputDir() string {
	return s.cfg.OutputDir
}

// Version returns the configured application version string.
func (s *Service) Version() string {
	return s.cfg.Version
}

// Done returns a channel that is closed when Shutdown is called.
func (s *Service) Done() <-chan struct{} {
	return s.baseCtx.Done()
}

// BeginShutdown marks the service as shutting down and cancels the root context
// and any active scan or extraction without blocking on worker completion.
func (s *Service) BeginShutdown() {
	s.mu.Lock()
	s.shuttingDown = true
	cancel := s.activeCancel
	baseCancel := s.baseCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if baseCancel != nil {
		baseCancel()
	}
}

// WaitWorkers waits for all tracked background workers to exit, or returns ctx.Err()
// if ctx expires first.
func (s *Service) WaitWorkers(ctx context.Context) error {
	return s.waitWorkers(ctx, false)
}

func (s *Service) waitWorkers(ctx context.Context, shutdown bool) error {
	done := make(chan error, 1)
	go func() {
		if shutdown {
			s.BeginShutdown()
		}
		s.workers.Wait()
		if shutdown {
			// Serialize with an in-flight watcher sweep, even if it already took the retry flag.
			s.cleanupMu.Lock()
			defer s.cleanupMu.Unlock()
			done <- s.retryStaleStagingLocked(ctx)
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ShutdownContext cancels all workers and waits for them and one pending cleanup sweep.
// The deadline bounds the wait, including time spent in filesystem calls.
func (s *Service) ShutdownContext(ctx context.Context) error {
	return s.waitWorkers(ctx, true)
}

// Shutdown waits for worker cleanup without a deadline.
func (s *Service) Shutdown() {
	_ = s.ShutdownContext(context.Background())
}

// SetDVDReader overrides the DVD IFO reader (used in unit tests).
func (s *Service) SetDVDReader(fn DVDReader) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readDVD = fn
}

// State returns a snapshot of the current application state.
func (s *Service) State() model.AppState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cloneStateLocked()
}

func (s *Service) cloneStateLocked() model.AppState {
	st := s.state
	st.Logs = append([]string(nil), s.state.Logs...)
	st.Progress.Completed = append([]string(nil), s.state.Progress.Completed...)
	st.Progress.Skipped = append([]string(nil), s.state.Progress.Skipped...)
	st.Progress.Failed = append([]string(nil), s.state.Progress.Failed...)
	st.Scan = cloneScan(s.state.Scan)
	return st
}

func cloneTitle(t model.Title) model.Title {
	t.Parts = append([]uint64(nil), t.Parts...)
	t.Aliases = append([]int(nil), t.Aliases...)
	return t
}

func cloneScan(src *model.DiscScan) *model.DiscScan {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Warnings = append([]string(nil), src.Warnings...)
	cp.OrderNumbers = append([]int(nil), src.OrderNumbers...)
	cp.SeasonEpisodes = append([]model.CatalogEpisode(nil), src.SeasonEpisodes...)
	if src.Titles != nil {
		cp.Titles = make([]model.Title, len(src.Titles))
		for i, t := range src.Titles {
			cp.Titles[i] = cloneTitle(t)
		}
	}
	if src.PhysicalTitles != nil {
		cp.PhysicalTitles = make([]model.Title, len(src.PhysicalTitles))
		for i, t := range src.PhysicalTitles {
			cp.PhysicalTitles[i] = cloneTitle(t)
		}
	}
	if src.Suggestions != nil {
		cp.Suggestions = make([]model.Suggestion, len(src.Suggestions))
		for i, sg := range src.Suggestions {
			sg.Title = cloneTitle(sg.Title)
			sg.Ambiguous = append([]model.Match(nil), sg.Ambiguous...)
			cp.Suggestions[i] = sg
		}
	}
	return &cp
}

// Subscribe returns a channel that receives AppState snapshots and an unsubscribe function.
func (s *Service) Subscribe() (<-chan model.AppState, func()) {
	ch := make(chan model.AppState, 16)
	s.mu.Lock()
	initial := s.cloneStateLocked()
	ch <- initial
	s.subscribers[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subscribers, ch)
		close(ch)
		s.mu.Unlock()
	}
}

func (s *Service) broadcastLocked() {
	s.state.Revision++
	s.state.UpdatedAt = time.Now().Format(time.RFC3339)
	snap := s.cloneStateLocked()
	for ch := range s.subscribers {
		select {
		case ch <- snap:
		default:
			// Drop stale frame if slow client hasn't drained yet.
			select {
			case <-ch:
			default:
			}
			ch <- snap // Only the lock holder can send, and the drain made room.
		}
	}
}

func (s *Service) addLog(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.addLogLocked(msg)
	s.mu.Unlock()
}

func (s *Service) addLogLocked(msg string) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	s.state.Logs = append(s.state.Logs, line)
	if len(s.state.Logs) > 200 {
		s.state.Logs = s.state.Logs[len(s.state.Logs)-200:]
	}
	s.broadcastLocked()
}

func isBusyPhase(phase string) bool {
	return phase == "scanning" || phase == "extracting" || phase == "ejecting"
}

func discIdentityKey(props model.DriveProps) string {
	if props.FSUUID != "" {
		return fmt.Sprintf("%s|%s|%s", props.Device, props.FSUUID, props.FSLabel)
	}
	return fmt.Sprintf("%s||%s|%s", props.Device, props.FSLabel, props.DiskSeq)
}

// StartWatcher polls optical drives in the background and triggers auto-scan on new disc insert.
func (s *Service) StartWatcher(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()

	var lastProbeError string
	checkOnce := func() {
		if ctx.Err() != nil {
			return
		}
		s.retryStaleStagingOnce()
		s.mu.RLock()
		phase := s.state.Phase
		autoScan := s.state.AutoScan
		lastKey := s.lastSeenKey
		startSeq := s.scanSeq
		startOpID := s.activeOpID
		s.mu.RUnlock()

		if isBusyPhase(phase) {
			return
		}
		props, err := s.drives.Detect(ctx, s.cfg.RequestedDev)
		if ctx.Err() != nil {
			return
		}
		unchangedLocked := func() bool {
			return s.scanSeq == startSeq && s.activeOpID == startOpID && !isBusyPhase(s.state.Phase)
		}
		if err != nil && !errors.Is(err, drive.ErrNoDisc) && !errors.Is(err, drive.ErrTrayOpen) {
			if msg := err.Error(); msg != lastProbeError {
				s.mu.Lock()
				if unchangedLocked() {
					lastProbeError = msg
					s.addLogLocked("Drive detection failed: " + msg)
				}
				s.mu.Unlock()
			}
			return
		}
		lastProbeError = ""
		if err != nil {
			if lastKey != "" {
				s.mu.Lock()
				if unchangedLocked() {
					s.lastSeenKey = ""
					if s.state.Phase == "ready" || s.state.Phase == "done" || s.state.Phase == "error" || s.state.Scan != nil {
						s.scanSeq++
						s.dvdAliases = nil
						s.state.Phase = "idle"
						s.state.Message = "Disc removed. Waiting for next disc..."
						s.state.Scan = nil
						s.state.Progress = model.ProgressState{}
						s.broadcastLocked()
					}
				}
				s.mu.Unlock()
			}
			return
		}
		key := discIdentityKey(props)
		if key != lastKey {
			if autoScan {
				s.startAutoScanIfUnchanged(startSeq, startOpID, key, props.Device)
			} else {
				s.mu.Lock()
				if !unchangedLocked() {
					s.mu.Unlock()
					return
				}
				s.lastSeenKey = key
				s.state.DrivePath = props.Device
				s.scanSeq++
				s.dvdAliases = nil
				s.state.Scan = nil
				s.state.Progress = model.ProgressState{}
				s.state.Phase = "idle"
				s.state.Message = "New disc detected. Click Rescan Disc to scan."
				s.broadcastLocked()
				s.mu.Unlock()
			}
		}
	}

	checkOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkOnce()
		}
	}
}

// startAutoScanIfUnchanged atomically verifies that neither scanSeq nor activeOpID changed
// since the watcher probe began before reserving the scan and updating watcher metadata.
func (s *Service) startAutoScanIfUnchanged(startSeq, startOpID uint64, key, dev string) {
	s.mu.Lock()
	if s.shuttingDown || isBusyPhase(s.state.Phase) || s.scanSeq != startSeq || s.activeOpID != startOpID {
		s.mu.Unlock()
		return
	}
	scanCtx, cancel, opID := s.reserveScanLocked(s.baseCtx, true)
	s.lastSeenKey = key
	s.state.DrivePath = dev
	s.broadcastLocked()
	s.mu.Unlock()
	go func() {
		defer s.workers.Done()
		_ = s.runScan(scanCtx, cancel, opID, "")
	}()
}

// StartScan validates that no operation is in progress and launches a disc scan in the
// background tied to the service lifecycle context (not an HTTP request context).
func (s *Service) StartScan(overrideTitle string) error {
	scanCtx, cancel, opID, err := s.beginScan(s.baseCtx, true)
	if err != nil {
		return err
	}
	go func() {
		defer s.workers.Done()
		_ = s.runScan(scanCtx, cancel, opID, overrideTitle)
	}()
	return nil
}

// Scan inspects the currently inserted disc and queries TheDiscDB for suggestions.
func (s *Service) Scan(ctx context.Context, overrideTitle string) error {
	scanCtx, cancel, opID, err := s.beginScan(ctx, false)
	if err != nil {
		return err
	}
	return s.runScan(scanCtx, cancel, opID, overrideTitle)
}

func (s *Service) beginScan(parentCtx context.Context, trackWorker bool) (context.Context, context.CancelFunc, uint64, error) {
	if parentCtx == nil {
		parentCtx = s.baseCtx
	}
	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		return nil, nil, 0, errors.New("service is shutting down")
	}
	if isBusyPhase(s.state.Phase) {
		s.mu.Unlock()
		return nil, nil, 0, errors.New("an operation is already in progress")
	}
	scanCtx, cancel, opID := s.reserveScanLocked(parentCtx, trackWorker)
	s.broadcastLocked()
	s.mu.Unlock()
	if inv, ok := s.drives.(interface{ InvalidateCache(string) }); ok {
		inv.InvalidateCache(s.cfg.RequestedDev)
	}
	return scanCtx, cancel, opID, nil
}

func (s *Service) reserveScanLocked(parentCtx context.Context, trackWorker bool) (context.Context, context.CancelFunc, uint64) {
	scanCtx, cancel := context.WithCancel(parentCtx)
	s.activeOpID++
	opID := s.activeOpID
	s.activeCancel = cancel
	// Invalidate any previous scan so a failed replacement scan never leaves obsolete titles actionable.
	s.scanSeq++
	s.dvdAliases = nil
	s.state.Scan = nil
	s.state.Phase = "scanning"
	s.state.Message = "Scanning disc..."
	s.state.Progress = model.ProgressState{}
	if trackWorker {
		s.workers.Add(1)
	}
	return scanCtx, cancel, opID
}

func (s *Service) finishOperation(opID uint64, cancel context.CancelFunc) {
	s.mu.Lock()
	if s.activeOpID == opID {
		s.activeCancel = nil
	}
	s.mu.Unlock()
	cancel()
}

func (s *Service) runScan(scanCtx context.Context, cancel context.CancelFunc, opID uint64, overrideTitle string) error {
	defer s.finishOperation(opID, cancel)

	props, err := s.drives.Detect(scanCtx, s.cfg.RequestedDev)
	if err != nil {
		switch {
		case errors.Is(err, drive.ErrTrayOpen):
			s.failState(opID, "%s. Close the tray and try again.", capitalizeFirst(err.Error()))
		case errors.Is(err, drive.ErrDriveNotReady):
			s.failState(opID, "%s. Wait for the disc to spin up and try again.", capitalizeFirst(err.Error()))
		case errors.Is(err, drive.ErrDiscUnreadable):
			s.failState(opID, "%s. Clean or reseat the disc and try again.", capitalizeFirst(err.Error()))
		default:
			s.failState(opID, "No disc detected: %v", err)
		}
		return err
	}
	s.addLog("Detected disc in %s (label=%q, uuid=%s)", props.Device, props.FSLabel, props.FSUUID)

	scan, aliases, err := s.readDiscMetadata(scanCtx, props)
	if err != nil {
		s.failState(opID, "Scan failed: %v", err)
		return err
	}

	s.applyCatalog(scanCtx, scan, overrideTitle, 0)

	s.mu.Lock()
	if s.activeOpID != opID {
		s.mu.Unlock()
		return errors.New("disc state changed during scan")
	}
	s.activeCancel = nil
	// Cancel and BeginShutdown record their intent before cancelling the context.
	if err := scanCtx.Err(); err != nil || s.cancelledOpID == opID || s.shuttingDown {
		s.mu.Unlock()
		s.failState(opID, "Scan cancelled.")
		if err == nil {
			return context.Canceled
		}
		return err
	}
	scan.ScanID = s.nextScanIDLocked()
	s.dvdAliases = aliases
	s.lastSeenKey = discIdentityKey(props)
	s.state.DrivePath = props.Device
	s.state.Scan = scan
	s.state.Phase = "ready"
	s.state.Message = fmt.Sprintf("Ready: %s (%d titles found)", scan.Label, len(scan.Titles))
	s.broadcastLocked()
	s.mu.Unlock()
	s.addLog("Scan complete: %s (%d suggestions)", scan.Label, len(scan.Suggestions))
	return nil
}

func (s *Service) readDiscMetadata(ctx context.Context, props model.DriveProps) (*model.DiscScan, map[string][]int, error) {
	if err := s.drives.CheckBusy(props.Device); err != nil {
		return nil, nil, err
	}

	var scan *model.DiscScan
	var aliases map[string][]int

	for attempt := 0; attempt < 2; attempt++ {
		var (
			label, alt, medium, gid string
			titles, phys            []model.Title
			order                   []model.Title
			playAllNum              int
			warnings                []string
			nativeDVD               bool
			readErr                 error
		)

		label = props.FSLabel
		alt = props.VolumeSet
		if props.IsDVD {
			s.addLog("Reading DVD navigation IFOs from %s...", props.Device)
			s.mu.RLock()
			readDVD := s.readDVD
			s.mu.RUnlock()
			if dvdTitles, err := readDVD(props.Device); err == nil && len(dvdTitles) > 0 {
				nativeDVD = true
				medium = "DVD"
				phys = dvdTitles
				lay := dvd.Layout(dvdTitles)
				titles = lay.Unique
				aliases = lay.Aliases
				order = lay.Order
				if lay.PlayAll != nil {
					playAllNum = lay.PlayAll.Number
				}
			} else {
				if err != nil {
					warnings = append(warnings, fmt.Sprintf("Direct DVD IFO read fell back to MakeMKV: %v", err))
				}
				s.addLog("Scanning %s with MakeMKV...", props.Device)
			}
		} else {
			s.addLog("Scanning %s with MakeMKV (this may take ~30–60s on Blu-ray)...", props.Device)
		}
		if !nativeDVD {
			var info makemkv.InfoResult
			info, readErr = s.mkv.Info(ctx, props.Device)
			if readErr == nil {
				if info.Label != "" {
					if label != "" && label != info.Label && (!props.IsDVD || alt == "") {
						alt = label
					}
					label = info.Label
				}
				if alt == "" {
					alt = info.AltLabel
				}
				medium, gid, titles = info.Medium, info.GlobalDiscID, info.Titles
				warnings = append(warnings, info.Warnings...)
			}
		}

		fresh, refErr := s.drives.RefreshAfterEvent(ctx, props.Device, props.DiskSeq, props.FSUUID)
		if refErr != nil {
			return nil, nil, refErr
		}
		if readErr != nil {
			if fresh == nil || attempt == 1 {
				return nil, nil, readErr
			}
			props = *fresh
			s.addLog("Drive event interrupted scan; retrying once...")
			continue
		}
		if fresh != nil {
			props = *fresh
			if nativeDVD {
				if attempt == 1 {
					break
				}
				s.addLog("Drive event during DVD IFO read; rescanning once...")
				continue
			}
		}

		orderNums := make([]int, len(order))
		for i, t := range order {
			orderNums[i] = t.Number
		}
		scan = &model.DiscScan{
			Device:         props.Device,
			Medium:         medium,
			Label:          label,
			AltLabel:       alt,
			GlobalDiscID:   gid,
			FSUUID:         props.FSUUID,
			DiskSeq:        props.DiskSeq,
			NativeDVD:      nativeDVD,
			Warnings:       warnings,
			Titles:         titles,
			PhysicalTitles: phys,
			PlayAllNumber:  playAllNum,
			OrderNumbers:   orderNums,
		}
		return scan, aliases, nil
	}
	return nil, nil, errors.New("repeated drive resets interrupted disc scan")
}

// Relookup re-queries TheDiscDB against the already-scanned disc without touching the optical drive.
func (s *Service) Relookup(ctx context.Context, queryTitle string, seasonOverride int) error {
	s.mu.Lock()
	if s.state.Scan == nil {
		s.mu.Unlock()
		return errors.New("no scanned disc to re-match; scan a disc first")
	}
	if isBusyPhase(s.state.Phase) {
		s.mu.Unlock()
		return errors.New("cannot re-match while scanning, extracting, or ejecting")
	}
	scanCopy := cloneScan(s.state.Scan)
	origSeq := s.scanSeq
	origOpID := s.activeOpID
	s.mu.Unlock()

	s.addLog("Re-matching catalog with title=%q season=%d...", queryTitle, seasonOverride)
	s.applyCatalog(ctx, scanCopy, queryTitle, seasonOverride)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.scanSeq != origSeq || s.activeOpID != origOpID || s.state.Scan == nil || isBusyPhase(s.state.Phase) {
		return errors.New("disc state changed during catalog lookup")
	}
	scanCopy.ScanID = s.nextScanIDLocked()
	s.state.Scan = scanCopy
	s.state.Message = fmt.Sprintf("Updated suggestions for %q", scanCopy.QueryTitle)
	s.broadcastLocked()
	return nil
}

func (s *Service) applyCatalog(ctx context.Context, scan *model.DiscScan, overrideTitle string, seasonOverride int) {
	season := seasonOverride
	if season <= 0 {
		season = catalog.ParseSeason(scan.Label)
		if season == 0 {
			season = catalog.ParseSeason(scan.AltLabel)
		}
	}
	discNum := catalog.ParseDiscNumber(scan.Label + " " + scan.AltLabel)
	scan.Season = season
	scan.DiscNumber = discNum

	overrideTitle = strings.TrimSpace(overrideTitle)
	hint := overrideTitle
	if hint == "" {
		hint = catalog.TitleHint(scan.Label)
		if hint == "" {
			hint = catalog.TitleHint(scan.AltLabel)
		}
	}
	scan.QueryTitle = hint
	scan.CatalogError = ""
	scan.CatalogSource = "none"

	// Reconstruct order slice from scan.OrderNumbers before lookup so we know whether this looks like a TV disc.
	byNum := make(map[int]model.Title, len(scan.Titles))
	for _, t := range scan.Titles {
		byNum[t.Number] = t
	}
	var order []model.Title
	for _, num := range scan.OrderNumbers {
		if t, ok := byNum[num]; ok {
			order = append(order, t)
		}
	}

	var nodes []catalog.MediaNode
	var lookupErr error
	if s.catalog != nil && (hint != "" || scan.GlobalDiscID != "") {
		lookup := func(value string, byID bool) {
			n, src, err := s.catalog.Lookup(ctx, value, byID)
			if err != nil {
				lookupErr = errors.Join(lookupErr, err)
			} else if len(n) > 0 {
				nodes, scan.CatalogSource, lookupErr = n, src, nil
				if !byID {
					hint, scan.QueryTitle = value, value
				}
			}
		}
		if scan.GlobalDiscID != "" && overrideTitle == "" {
			lookup(scan.GlobalDiscID, true)
		}
		if len(nodes) == 0 && hint != "" {
			lookup(hint, false)
		}
		if len(nodes) == 0 && overrideTitle == "" && scan.AltLabel != "" {
			if altHint := catalog.TitleHint(scan.AltLabel); altHint != "" && !strings.EqualFold(altHint, hint) {
				lookup(altHint, false)
			}
		}
	}

	hist := s.snapshotDiscHistory(scan)

	canonicalMedia := catalog.CanonicalMediaTitle(nodes)
	fallbackMedia := canonicalMedia
	if fallbackMedia == "" {
		fallbackMedia = scan.QueryTitle
	}
	rawExisting := scanExistingForMedia(s.cfg.OutputDir, fallbackMedia, scan.QueryTitle, season)
	confirmedTitleEps, forShow := confirmedTitleEpisodesForDisc(hist, scan, fallbackMedia, overrideTitle, seasonOverride)
	existingEps, confirmedStartEp := filterExistingEpisodesForDisc(rawExisting, hist, order, fallbackMedia, scan.QueryTitle, season, forShow)

	matchOpts := catalog.MatchOptions{
		Season:                 season,
		DiscNumber:             discNum,
		GlobalDiscID:           scan.GlobalDiscID,
		PlayAllNum:             scan.PlayAllNumber,
		NativeDVD:              scan.NativeDVD,
		ExistingEpisodes:       existingEps,
		ConfirmedStartEp:       confirmedStartEp,
		ConfirmedTitleEpisodes: confirmedTitleEps,
	}
	choices := catalog.MatchCatalogWithOptions(nodes, scan.Titles, order, matchOpts)
	pickerSeason := season
	noPrimary := !hasPrimaryMatch(choices)
	onlySubseq := !noPrimary && onlySubsequencePrimaryMatches(choices)
	// Only confirmations for this show anchor the season. Retain all physical
	// title assignments in retryOpts so a runtime retry cannot reassign them.
	if (noPrimary || onlySubseq) && season > 0 && seasonOverride <= 0 && len(forShow) == 0 && len(nodes) > 0 {
		// Run primary-catalog all-season recovery BEFORE invoking metadata-only fallback
		// so a mislabeled disc (e.g. S2 on an S3 disc) recovers stronger verified catalog matches
		// or a complete unambiguous Play All run first.
		retryOpts := matchOpts
		retryOpts.Season = 0
		retryOpts.ExistingEpisodes = nil
		retryChoices := catalog.MatchCatalogWithOptions(nodes, scan.Titles, order, retryOpts)
		if (noPrimary && hasPrimaryMatch(retryChoices)) ||
			(onlySubseq && (maxPrimaryRank(retryChoices) >= model.RankDiscRuntime || hasCompleteUnambiguousOrderRun(retryChoices, order))) {
			choices = retryChoices
			pickerSeason = singleMatchedEpisodeSeason(choices)
			if pickerSeason > 0 && pickerSeason != season {
				season, scan.Season = pickerSeason, pickerSeason
				rawExisting = scanExistingForMedia(s.cfg.OutputDir, fallbackMedia, scan.QueryTitle, season)
				existingEps, _ = filterExistingEpisodesForDisc(rawExisting, hist, order, fallbackMedia, scan.QueryTitle, season, forShow)
			}
		}
	}

	// Fall back to episode metadata lookup (e.g. TVMaze) for TV-like discs when the primary
	// catalog produced no primary episode/movie matches (whether TheDiscDB had zero entries,
	// only non-TV entries, only short placeholder stubs, or an incomplete season).
	queriedEpisodeFallback := false
	needEpisodeFallback := !hasPrimaryMatch(choices)
	if needEpisodeFallback && s.catalog != nil && hint != "" && isTVContext(season, order, scan.Titles, scan.PlayAllNumber) {
		if epLookup, ok := s.catalog.(catalog.EpisodeLookup); ok {
			queriedEpisodeFallback = true
			tvNodes, tvSrc, tvErr := lookupCompatibleEpisodes(ctx, epLookup, nodes, hint, pickerSeason)
			if tvErr == nil && len(tvNodes) > 0 {
				if len(nodes) == 0 {
					nodes = tvNodes
					scan.CatalogSource = tvSrc
					lookupErr = nil
					s.addLog("Using %s fallback for %q (%d season episode entries).", tvSrc, hint, countEpisodeEntries(tvNodes))
				} else {
					nodes = append(nodes, tvNodes...)
					scan.CatalogSource = tvSrc
					s.addLog("Supplemented catalog with %s episode list for Season %d.", tvSrc, pickerSeason)
				}
				canonicalMedia = catalog.CanonicalMediaTitle(nodes)
				fallbackMedia = canonicalMedia
				if fallbackMedia == "" {
					fallbackMedia = scan.QueryTitle
				}
				rawExisting = scanExistingForMedia(s.cfg.OutputDir, fallbackMedia, scan.QueryTitle, season)
				confirmedTitleEps, forShow = confirmedTitleEpisodesForDisc(hist, scan, fallbackMedia, overrideTitle, seasonOverride)
				existingEps, confirmedStartEp = filterExistingEpisodesForDisc(rawExisting, hist, order, fallbackMedia, scan.QueryTitle, season, forShow)
				matchOpts.ExistingEpisodes = existingEps
				matchOpts.ConfirmedStartEp = confirmedStartEp
				matchOpts.ConfirmedTitleEpisodes = confirmedTitleEps
				choices = catalog.MatchCatalogWithOptions(nodes, scan.Titles, order, matchOpts)
			} else if tvErr != nil {
				s.addLog("Warning: episode fallback lookup failed: %v", tvErr)
			}
		}
	}

	if lookupErr != nil {
		scan.CatalogSource = "error"
		scan.CatalogError = lookupErr.Error()
		s.addLog("Warning: TheDiscDB lookup failed: %v", lookupErr)
	}

	scan.CatalogMedia = canonicalMedia

	matchedCount := 0
	for _, t := range scan.Titles {
		if scan.PlayAllNumber > 0 && t.Number == scan.PlayAllNumber {
			continue
		}
		if len(choices[t.Number]) > 0 {
			matchedCount++
		}
	}
	scan.CatalogMatches = matchedCount
	_, scan.SeasonEpisodes = catalog.ExtractSeasonEpisodes(nodes, pickerSeason, s.cfg.OutputDir)

	// If primary matches succeeded but the extracted season picker still has a gap or missing
	// head/tail episodes, supplement SeasonEpisodes from TVMaze without altering primary matches.
	if !queriedEpisodeFallback && seasonEpisodesNeedSupplement(scan.SeasonEpisodes, pickerSeason, discNum, existingEps) &&
		s.catalog != nil && hint != "" && isTVContext(season, order, scan.Titles, scan.PlayAllNumber) {
		if epLookup, ok := s.catalog.(catalog.EpisodeLookup); ok {
			tvNodes, tvSrc, tvErr := lookupCompatibleEpisodes(ctx, epLookup, nodes, hint, pickerSeason)
			if tvErr == nil && len(tvNodes) > 0 {
				combined := make([]catalog.MediaNode, 0, len(nodes)+len(tvNodes))
				combined = append(combined, nodes...)
				combined = append(combined, tvNodes...)
				_, supplemented := catalog.ExtractSeasonEpisodes(combined, pickerSeason, s.cfg.OutputDir)
				if len(supplemented) > len(scan.SeasonEpisodes) {
					scan.SeasonEpisodes = supplemented
					s.addLog("Supplemented Season %d episode list with %s (%d episodes).", pickerSeason, tvSrc, len(supplemented))
				}
			} else if tvErr != nil {
				s.addLog("Warning: episode supplement lookup failed: %v", tvErr)
			}
		}
	}

	scan.Suggestions = catalog.BuildSuggestionsWithOptions(
		scan.Titles, order, scan.PlayAllNumber, choices, catalog.BuildOptions{
			Label:            scan.Label,
			FallbackMedia:    fallbackMedia,
			OutputDir:        s.cfg.OutputDir,
			Season:           season,
			DiscNumber:       discNum,
			CatalogSource:    scan.CatalogSource,
			ExistingEpisodes: existingEps,
		},
	)
	applyDiscHistoryToSuggestions(scan, hist, s.cfg.OutputDir, overrideTitle, seasonOverride)
}

func strongDiscKey(scan *model.DiscScan) string {
	if scan == nil {
		return ""
	}
	if gid := strings.ToUpper(strings.TrimSpace(scan.GlobalDiscID)); gid != "" {
		return "gid:" + gid
	}
	if uuid := strings.TrimSpace(scan.FSUUID); uuid != "" && !isDegenerateUUID(uuid) {
		return fmt.Sprintf("uuid:%s|%s|%s", uuid, scan.Label, scan.AltLabel)
	}
	return ""
}

func isDegenerateUUID(u string) bool {
	for _, r := range u {
		if r != '0' && r != '-' && r != '_' && r != ' ' {
			return false
		}
	}
	return true
}

func insertionDiscKey(scan *model.DiscScan) string {
	if scan == nil || scan.Device == "" || scan.DiskSeq == "" {
		return ""
	}
	return fmt.Sprintf("seq:%s|%s|%s", scan.Device, scan.DiskSeq, scan.Label)
}

func discHistoryKeys(scan *model.DiscScan) []string {
	if scan == nil {
		return nil
	}
	var keys []string
	if k := strongDiscKey(scan); k != "" {
		keys = append(keys, k)
	}
	if k := insertionDiscKey(scan); k != "" {
		keys = append(keys, k)
	}
	return keys
}

func normalizeMediaKey(media string) string {
	if comp, err := plex.Component(media); err == nil {
		return strings.ToLower(comp)
	}
	return strings.ToLower(strings.TrimSpace(media))
}

func showSeasonKey(media string, season int) string {
	m := normalizeMediaKey(media)
	if m == "" || season < 0 {
		return ""
	}
	return fmt.Sprintf("%s|%d", m, season)
}

func parseSeasonString(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	norm := strings.TrimLeft(raw, "0")
	if norm == "" {
		return 0, true
	}
	n, err := strconv.Atoi(norm)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func (h *discRipHistory) rippedFor(primary, query string, season int) map[int]bool {
	if h == nil || len(h.rippedByShow) == 0 || season <= 0 {
		return nil
	}
	var out map[int]bool
	for _, media := range []string{primary, query} {
		k := showSeasonKey(media, season)
		if k == "" {
			continue
		}
		for ep := range h.rippedByShow[k] {
			if out == nil {
				out = make(map[int]bool)
			}
			out[ep] = true
		}
	}
	return out
}

func confirmedTitleEpisodesForDisc(h *discRipHistory, scan *model.DiscScan, primary, overrideTitle string, season int) (confirmed, forShow map[int]catalog.ConfirmedEpisode) {
	if h == nil || scan == nil || len(h.confirmedByTitle) == 0 {
		return nil, nil
	}
	wantPrimary := normalizeMediaKey(primary)
	wantQuery := normalizeMediaKey(scan.QueryTitle)
	explicitTitle := strings.TrimSpace(overrideTitle) != ""
	byNum := make(map[int]model.Title, len(scan.Titles))
	for _, t := range scan.Titles {
		byNum[t.Number] = t
	}

	for tNum, rec := range h.confirmedByTitle {
		t, exists := byNum[tNum]
		if !exists || !confirmedMatchesTitle(rec, scan.NativeDVD, t) || rec.item.Kind != "Episode" {
			continue
		}
		sn, ok := parseSeasonString(rec.item.Season)
		if !ok || (season > 0 && sn != season) {
			continue
		}
		m := normalizeMediaKey(rec.item.Media)
		sameShow := m == wantPrimary || m == wantQuery
		if m == "" || (explicitTitle && !sameShow) {
			continue
		}
		if epStart, epEnd, ok := catalog.ParseEpisodeSpan(rec.item.Episode); ok {
			if confirmed == nil {
				confirmed = make(map[int]catalog.ConfirmedEpisode)
				forShow = make(map[int]catalog.ConfirmedEpisode)
			}
			confirmed[tNum] = catalog.ConfirmedEpisode{
				Season:  strconv.Itoa(sn),
				EpStart: epStart,
				EpEnd:   epEnd,
			}
			// An edited show name still identifies the physical title on automatic
			// scans, but must not move the catalog show's library cutoff.
			if sameShow {
				forShow[tNum] = confirmed[tNum]
			}
		}
	}
	return confirmed, forShow
}

func filterExistingEpisodesForDisc(existing map[int]bool, h *discRipHistory, order []model.Title, primary, query string, season int, forShow map[int]catalog.ConfirmedEpisode) (map[int]bool, int) {
	if h == nil || season <= 0 {
		return existing, 0
	}
	seasonStr := strconv.Itoa(season)
	exclude := h.rippedFor(primary, query, season)
	minImpliedStart := 0
	consistentStart := 0
	startConflict := false
	if len(forShow) > 0 {
		// If a confirmed Play All mapping exists on this disc for the active season (e.g. an
		// E04-only retry on Disc 1 even when E07-12 already exist on disk), cap library advancement
		// strictly below this disc's implied starting episode and anchor fuzzy runtime matching to
		// the consistent confirmed start so incomplete catalogs (e.g. E13-18) never override it.
		if len(order) >= 2 {
			for k, t := range order {
				conf, ok := forShow[t.Number]
				if !ok || conf.Season != seasonStr {
					continue
				}
				impliedStart := conf.EpStart - k
				if impliedStart >= 1 {
					if minImpliedStart == 0 || impliedStart < minImpliedStart {
						minImpliedStart = impliedStart
					}
					if consistentStart == 0 {
						consistentStart = impliedStart
					} else if consistentStart != impliedStart {
						startConflict = true
					}
				}
			}
		}
		// Also exclude any confirmed title's own episode span for the active season directly.
		for _, conf := range forShow {
			if conf.Season == seasonStr {
				if exclude == nil {
					exclude = make(map[int]bool)
				}
				for ep := conf.EpStart; ep <= conf.EpEnd; ep++ {
					exclude[ep] = true
				}
			}
		}
	}

	confirmedStartEp := 0
	if consistentStart > 0 && !startConflict {
		confirmedStartEp = consistentStart
	}
	if len(existing) == 0 || (len(exclude) == 0 && minImpliedStart == 0) {
		return existing, confirmedStartEp
	}
	out := make(map[int]bool, len(existing))
	for ep := range existing {
		if exclude[ep] {
			continue
		}
		if minImpliedStart > 0 && ep >= minImpliedStart {
			continue
		}
		out[ep] = true
	}
	if len(out) == 0 {
		return nil, confirmedStartEp
	}
	return out, confirmedStartEp
}

func confirmedMatchesTitle(rec confirmedTitle, nativeDVD bool, t model.Title) bool {
	if rec.nativeDVD != nativeDVD {
		return false
	}
	if rec.source != "" && t.Source != "" && rec.source != t.Source {
		return false
	}
	if rec.seconds > 0 && t.Seconds > 0 && absIntDiff(rec.seconds, t.Seconds) > model.ToleranceSeconds {
		return false
	}
	return true
}

func (s *Service) snapshotDiscHistory(scan *model.DiscScan) *discRipHistory {
	keys := discHistoryKeys(scan)
	if len(keys) == 0 {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var snap *discRipHistory
	for _, k := range keys {
		h := s.discHistory[k]
		if h == nil {
			continue
		}
		if snap == nil {
			snap = &discRipHistory{
				rippedByShow:     make(map[string]map[int]bool),
				confirmedByTitle: make(map[int]confirmedTitle),
			}
		}
		for sk, eps := range h.rippedByShow {
			if snap.rippedByShow[sk] == nil {
				snap.rippedByShow[sk] = make(map[int]bool, len(eps))
			}
			for ep := range eps {
				snap.rippedByShow[sk][ep] = true
			}
		}
		for tNum, rec := range h.confirmedByTitle {
			if _, exists := snap.confirmedByTitle[tNum]; !exists {
				snap.confirmedByTitle[tNum] = rec
			}
		}
	}
	return snap
}

func (s *Service) recordDiscEntriesLocked(scan *model.DiscScan, skipped []confirmedTitle, current *confirmedTitle, completed bool) {
	keys := discHistoryKeys(scan)
	if len(keys) == 0 {
		return
	}
	if len(s.discHistory) >= maxDiscHistoryKeys {
		// Evict entries that don't belong to the active disc to keep memory bounded.
		keep := make(map[string]bool, len(keys))
		for _, k := range keys {
			keep[k] = true
		}
		for k := range s.discHistory {
			if !keep[k] {
				delete(s.discHistory, k)
			}
		}
	}

	recordOne := func(h *discRipHistory, rec confirmedTitle, addRipped bool) {
		it := rec.item
		if model.IsBonus(it.Kind) {
			return // A fresh catalog match is required on every scan.
		}
		h.confirmedByTitle[it.TitleNumber] = rec
		if !addRipped || it.Kind != "Episode" {
			return
		}
		sn, ok := parseSeasonString(it.Season)
		if !ok || sn <= 0 {
			return
		}
		epStart, epEnd, ok := catalog.ParseEpisodeSpan(it.Episode)
		if !ok {
			return
		}
		sk := showSeasonKey(it.Media, sn)
		if sk == "" {
			return
		}
		if h.rippedByShow[sk] == nil {
			h.rippedByShow[sk] = make(map[int]bool)
		}
		for ep := epStart; ep <= epEnd; ep++ {
			h.rippedByShow[sk][ep] = true
		}
	}

	for _, k := range keys {
		h := s.discHistory[k]
		if h == nil {
			h = &discRipHistory{
				rippedByShow:     make(map[string]map[int]bool),
				confirmedByTitle: make(map[int]confirmedTitle),
			}
			s.discHistory[k] = h
		}
		for _, skRec := range skipped {
			recordOne(h, skRec, true)
		}
		if current != nil {
			recordOne(h, *current, completed)
		}
	}
}

func absIntDiff(a, b int) int {
	if a > b {
		return a - b
	}
	return b - a
}

func applyDiscHistoryToSuggestions(scan *model.DiscScan, hist *discRipHistory, outputDir, overrideTitle string, seasonOverride int) {
	if scan == nil || hist == nil || len(hist.confirmedByTitle) == 0 {
		return
	}
	wantMedia := normalizeMediaKey(overrideTitle)
	wantCatalogMedia := normalizeMediaKey(scan.CatalogMedia)
	for i := range scan.Suggestions {
		sg := &scan.Suggestions[i]
		if sg.IsPlayAll || (model.IsBonus(sg.Kind) && sg.PlexPath != "") || sg.Confidence == "catalog" {
			continue
		}
		rec, ok := hist.confirmedByTitle[sg.Title.Number]
		if !ok || !confirmedMatchesTitle(rec, scan.NativeDVD, sg.Title) {
			continue
		}
		item := rec.item
		if wantMedia != "" {
			itemMedia := normalizeMediaKey(item.Media)
			if itemMedia != wantMedia && (wantCatalogMedia == "" || itemMedia != wantCatalogMedia) {
				continue
			}
		}
		if seasonOverride > 0 {
			sn, ok := parseSeasonString(item.Season)
			if !ok || sn != seasonOverride {
				continue
			}
		}
		sameMedia := sg.Kind == item.Kind && normalizeMediaKey(sg.Media) == normalizeMediaKey(item.Media)
		if sg.Confidence == "likely" && (item.Kind != "Episode" || sameMedia) {
			continue
		}
		sameMovie := sameMedia && item.Kind == "MainMovie" && sg.Confidence != "ambiguous"
		sameEpisode := sameMedia && item.Kind == "Episode" &&
			sameEpisodeSeason(sg.Season, item.Season) &&
			sameEpisodeCode(sg.Episode, item.Episode) &&
			strings.EqualFold(strings.TrimSpace(sg.EpisodeTitle), strings.TrimSpace(item.EpisodeTitle))

		sg.Kind = item.Kind
		sg.Media = item.Media
		sg.Season = item.Season
		sg.Episode = item.Episode
		sg.EpisodeTitle = item.EpisodeTitle
		sg.Hidden = false
		sg.Selected = false
		sg.Exists = false
		sg.PlexPath = ""
		sg.FromDiscHistory = true
		if rel, err := plex.RelativePath(item.Kind, item.Media, item.Season, item.Episode, item.EpisodeTitle); err == nil {
			sg.PlexPath = rel
			if outputDir != "" {
				sg.Exists, _ = plex.DestinationExists(outputDir, rel)
			}
		}
		if !sameEpisode {
			sg.Confidence = "possible"
			if !sameMovie {
				sg.ConfidenceRank = 0
			}
			sg.Ambiguous = nil
			sg.EpisodeHint = false
			m := model.Match{
				Kind:    item.Kind,
				Media:   item.Media,
				Title:   item.EpisodeTitle,
				Season:  item.Season,
				Episode: item.Episode,
			}
			sg.StatusLabel = m.Describe(model.RankFlatCorroborated) + " [previous mapping on this disc]"
		}
	}
}

func sameEpisodeSeason(a, b string) bool {
	sa, oka := parseSeasonString(a)
	sb, okb := parseSeasonString(b)
	return oka && okb && sa == sb
}

func sameEpisodeCode(a, b string) bool {
	sa, ea, oka := catalog.ParseEpisodeSpan(a)
	sb, eb, okb := catalog.ParseEpisodeSpan(b)
	return oka && okb && sa == sb && ea == eb
}

func scanExistingForMedia(outputDir, primary, query string, season int) map[int]bool {
	existing := catalog.ScanExistingEpisodes(outputDir, primary, season)
	if len(existing) == 0 && query != "" && !strings.EqualFold(query, primary) {
		existing = catalog.ScanExistingEpisodes(outputDir, query, season)
	}
	return existing
}

func hasPrimaryMatch(choices catalog.Choices) bool {
	for _, ranks := range choices {
		for _, matches := range ranks {
			for m := range matches {
				if m.Kind == "Episode" || m.Kind == "MainMovie" {
					return true
				}
			}
		}
	}
	return false
}

func lookupCompatibleEpisodes(ctx context.Context, lookup catalog.EpisodeLookup, primary []catalog.MediaNode, title string, season int) ([]catalog.MediaNode, string, error) {
	wantSeason := ""
	if season > 0 {
		wantSeason = strconv.Itoa(season)
	}
	seasonYears := make(map[int]bool)
	anyTVYears := make(map[int]bool)
	stubSeasonYears := make(map[int]bool)
	stubAnyTVYears := make(map[int]bool)
	for _, media := range primary {
		if media.Year <= 0 {
			continue
		}
		single := []catalog.MediaNode{media}
		if season > 0 && catalog.HasSeasonEpisodes(single, season) {
			seasonYears[media.Year] = true
		}
		if catalog.HasSeasonEpisodes(single, 0) {
			anyTVYears[media.Year] = true
		}
		for _, rel := range media.Releases {
			for _, disc := range rel.Discs {
				for _, entry := range disc.Titles {
					if entry.Item == nil || entry.Item.Type != "Episode" {
						continue
					}
					stubAnyTVYears[media.Year] = true
					if wantSeason != "" {
						sn := strings.TrimLeft(strings.TrimSpace(entry.Item.Season), "0")
						if sn == wantSeason {
							stubSeasonYears[media.Year] = true
						}
					}
				}
			}
		}
	}
	// Prefer usable entries over short stubs, then the requested season over other seasons.
	// Movie-only hits provide no evidence for a TV premiere year.
	for _, years := range []map[int]bool{seasonYears, anyTVYears, stubSeasonYears, stubAnyTVYears} {
		if len(years) > 1 {
			return nil, "error", errors.New("ambiguous primary TV premiere years")
		}
		for year := range years {
			return catalog.LookupEpisodesForYear(ctx, lookup, title, season, year)
		}
	}
	return catalog.LookupEpisodesForYear(ctx, lookup, title, season, 0)
}

func seasonEpisodesNeedSupplement(eps []model.CatalogEpisode, season, discNum int, existingEps map[int]bool) bool {
	if len(eps) == 0 {
		return true
	}
	if catalog.HasEpisodeGap(eps) {
		return true
	}
	if season <= 0 {
		return false
	}
	hasEp1 := false
	maxCatalogEp := 0
	for _, ep := range eps {
		start, end, ok := catalog.ParseEpisodeSpan(ep.Episode)
		if !ok {
			continue
		}
		if start == 1 {
			hasEp1 = true
		}
		if end > maxCatalogEp {
			maxCatalogEp = end
		}
	}
	if discNum == 1 && !hasEp1 {
		return true
	}
	if discNum != 1 && len(existingEps) > 0 && maxCatalogEp > 0 {
		maxExisting := 0
		for ep := range existingEps {
			if ep > maxExisting {
				maxExisting = ep
			}
		}
		if maxExisting >= maxCatalogEp {
			return true
		}
	}
	return false
}

func maxPrimaryRank(choices catalog.Choices) int {
	best := 0
	for _, ranks := range choices {
		for r, matches := range ranks {
			if r <= best {
				continue
			}
			for m := range matches {
				if m.Kind == "Episode" || m.Kind == "MainMovie" {
					best = r
					break
				}
			}
		}
	}
	return best
}

func onlySubsequencePrimaryMatches(choices catalog.Choices) bool {
	found := false
	for _, ranks := range choices {
		for r, matches := range ranks {
			isSubseqOrAmbig := (r >= model.RankSubseqPossible && r < model.RankFlatLikely) ||
				(r >= model.RankSubseqLikely && r < model.RankDiscRuntime) ||
				r == model.RankFlatAmbiguous
			for m := range matches {
				if m.Kind != "Episode" && m.Kind != "MainMovie" {
					continue
				}
				found = true
				if !isSubseqOrAmbig {
					return false
				}
			}
		}
	}
	return found
}

// The caller already accepts disc-runtime and higher primary matches.
// For weaker ranks, require one complete and unambiguous Play All sequence.
func hasCompleteUnambiguousOrderRun(choices catalog.Choices, order []model.Title) bool {
	if len(order) < 2 {
		return false
	}
	for _, t := range order {
		ranks := choices[t.Number]
		best := 0
		for r := range ranks {
			best = max(best, r)
		}
		isCompleteRank := (best >= len(order) && best < model.RankFlatAmbiguous) ||
			best == model.RankFlatLikely
		if !isCompleteRank || len(ranks[best]) != 1 {
			return false
		}
		for m := range ranks[best] {
			if m.Kind != "Episode" {
				return false
			}
		}
	}
	return true
}

func singleMatchedEpisodeSeason(choices catalog.Choices) int {
	season := 0
	for _, ranks := range choices {
		best := 0
		for r := range ranks {
			best = max(best, r)
		}
		for m := range ranks[best] {
			if m.Kind != "Episode" || m.Season == "" {
				continue
			}
			sn := catalog.ParseSeason("S" + m.Season)
			if sn <= 0 {
				continue
			}
			if season == 0 {
				season = sn
			} else if season != sn {
				return 0
			}
		}
	}
	return season
}

func isTVContext(season int, order, titles []model.Title, playAllNum int) bool {
	if season > 0 || len(order) >= 2 {
		return true
	}
	epLike := 0
	for _, t := range titles {
		if playAllNum > 0 && t.Number == playAllNum {
			continue
		}
		if t.Seconds >= 900 && t.Seconds <= 4200 && t.Chapters >= 3 {
			epLike++
		}
	}
	return epLike >= 2
}

func countEpisodeEntries(nodes []catalog.MediaNode) int {
	n := 0
	for _, m := range nodes {
		for _, r := range m.Releases {
			for _, d := range r.Discs {
				for _, e := range d.Titles {
					if e.Item != nil && e.Item.Type == "Episode" {
						n++
					}
				}
			}
		}
	}
	return n
}

// Extract validates the user's reviewed items and runs MakeMKV extraction in the background.
func (s *Service) Extract(ctx context.Context, req model.ExtractRequest) error {
	if len(req.Items) == 0 {
		return errors.New("no titles selected for extraction")
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		return errors.New("service is shutting down")
	}
	if isBusyPhase(s.state.Phase) {
		s.mu.Unlock()
		return errors.New("an operation is already in progress")
	}
	if s.state.Scan == nil {
		s.mu.Unlock()
		return errors.New("no scanned disc ready for extraction")
	}
	if req.ScanID == "" || req.ScanID != s.state.Scan.ScanID {
		s.mu.Unlock()
		return errors.New("scan is out of date; refresh the current disc before extracting")
	}
	scan := cloneScan(s.state.Scan)
	aliases := s.dvdAliases
	// Build lookup map of titles (include physical DVD titles so any explicit DVD title ID is valid).
	titleMap := make(map[int]model.Title)
	for _, t := range scan.Titles {
		titleMap[t.Number] = t
	}
	for _, t := range scan.PhysicalTitles {
		titleMap[t.Number] = t
	}

	bonuses := make(map[int]*model.Suggestion)
	for i := range scan.Suggestions {
		sg := &scan.Suggestions[i]
		if model.IsBonus(sg.Kind) && sg.Confidence == "catalog" && sg.PlexPath != "" {
			bonuses[sg.Title.Number] = sg
		}
	}

	type extractJob struct {
		item  model.ExtractItem
		title model.Title
		rel   string
		dest  string
		label string
	}
	var jobs []extractJob
	seenTitle := make(map[int]bool)
	seenDest := make(map[string]bool)
	for _, item := range req.Items {
		t, ok := titleMap[item.TitleNumber]
		if !ok {
			s.mu.Unlock()
			return fmt.Errorf("title %d not found in current scan", item.TitleNumber)
		}
		if seenTitle[item.TitleNumber] {
			s.mu.Unlock()
			return fmt.Errorf("title %d selected more than once", item.TitleNumber)
		}
		seenTitle[item.TitleNumber] = true
		if model.IsBonus(item.Kind) {
			sg := bonuses[item.TitleNumber]
			if sg == nil || sg.Kind != item.Kind || sg.EpisodeTitle != item.EpisodeTitle {
				s.mu.Unlock()
				return fmt.Errorf("title %d does not match a unique catalog bonus feature", item.TitleNumber)
			}
			item.Season, item.Episode = "", ""
		}

		rel, err := plex.RelativePath(item.Kind, item.Media, item.Season, item.Episode, item.EpisodeTitle)
		if err != nil {
			s.mu.Unlock()
			return fmt.Errorf("title %d invalid Plex path: %w", item.TitleNumber, err)
		}
		dest, err := plex.SafeJoin(s.cfg.OutputDir, rel)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if seenDest[dest] {
			s.mu.Unlock()
			return fmt.Errorf("duplicate destination path: %s", rel)
		}
		seenDest[dest] = true
		jobs = append(jobs, extractJob{
			item:  item,
			title: t,
			rel:   rel,
			dest:  dest,
			label: filepath.Base(rel),
		})
	}

	if req.AutoEject != nil {
		s.state.AutoEject = *req.AutoEject
	}
	autoEject := s.state.AutoEject
	extCtx, cancel := context.WithCancel(s.baseCtx)
	s.activeOpID++
	opID := s.activeOpID
	s.activeCancel = cancel
	s.state.Phase = "extracting"
	s.state.Message = fmt.Sprintf("Starting extraction of %d title(s)...", len(jobs))
	s.state.Progress = model.ProgressState{
		Active:     true,
		TotalItems: len(jobs),
	}
	s.workers.Add(1)
	s.broadcastLocked()
	s.mu.Unlock()

	go func() {
		defer s.workers.Done()
		defer s.finishOperation(opID, cancel)

		var dvdScan []model.Title
		var skippedItems []confirmedTitle
		hadOutcome := false
		failures := 0
		curSeq := scan.DiskSeq

		makeConfirmed := func(job extractJob) confirmedTitle {
			return confirmedTitle{
				item:      job.item,
				nativeDVD: scan.NativeDVD,
				source:    job.title.Source,
				seconds:   job.title.Seconds,
			}
		}

		recordFailure := func(job extractJob, err error) {
			failures++
			hadOutcome = true
			rec := makeConfirmed(job)
			s.addLog("ERROR %s: %v", job.rel, err)
			s.mu.Lock()
			s.state.Progress.Failed = append(s.state.Progress.Failed, fmt.Sprintf("%s: %v", job.rel, err))
			s.recordDiscEntriesLocked(scan, skippedItems, &rec, false)
			skippedItems = nil
			s.broadcastLocked()
			s.mu.Unlock()
		}

		recordFile := func(idx int, job extractJob, skipped bool) {
			var seasonExisting map[int]bool
			var hasSeasonNum bool
			if job.item.Kind == "Episode" {
				if sn, ok := parseSeasonString(job.item.Season); ok && sn >= 0 {
					hasSeasonNum = true
					seasonExisting = catalog.ScanExistingSeason(s.cfg.OutputDir, job.item.Media, sn)
					if epStart, epEnd, ok := catalog.ParseEpisodeSpan(job.item.Episode); ok {
						if seasonExisting == nil {
							seasonExisting = make(map[int]bool)
						}
						for ep := epStart; ep <= epEnd; ep++ {
							seasonExisting[ep] = true
						}
					}
				}
			}
			s.mu.Lock()
			rec := makeConfirmed(job)
			if skipped {
				s.state.Progress.CurrentTitle = job.label
				s.state.Progress.CurrentDest = job.rel
				skippedItems = append(skippedItems, rec)
				s.state.Progress.Skipped = append(s.state.Progress.Skipped, job.rel)
			} else {
				hadOutcome = true
				s.state.Progress.Completed = append(s.state.Progress.Completed, job.rel)
				s.recordDiscEntriesLocked(scan, skippedItems, &rec, true)
				skippedItems = nil
			}
			s.state.Progress.CurrentIndex = idx + 1
			s.state.Progress.TitlePercent = 100
			s.state.Progress.TotalPercent = float64(idx+1) * 100.0 / float64(len(jobs))
			// Update suggestion with the actually confirmed naming and destination path.
			if s.state.Scan != nil {
				for si := range s.state.Scan.Suggestions {
					sg := &s.state.Scan.Suggestions[si]
					if sg.Title.Number == job.title.Number {
						sg.Kind = job.item.Kind
						sg.Media = job.item.Media
						sg.Season = job.item.Season
						sg.Episode = job.item.Episode
						sg.EpisodeTitle = job.item.EpisodeTitle
						sg.PlexPath = job.rel
					}
					if sg.PlexPath == job.rel {
						sg.Exists = true
						sg.Selected = false
					}
				}
				if job.item.Kind == "Episode" && hasSeasonNum && len(s.state.Scan.SeasonEpisodes) > 0 {
					itemMedia := normalizeMediaKey(job.item.Media)
					scanMedia := normalizeMediaKey(s.state.Scan.CatalogMedia)
					if scanMedia == "" {
						scanMedia = normalizeMediaKey(s.state.Scan.QueryTitle)
					}
					if itemMedia != "" && itemMedia == scanMedia {
						for ei := range s.state.Scan.SeasonEpisodes {
							if !sameEpisodeSeason(s.state.Scan.SeasonEpisodes[ei].Season, job.item.Season) {
								continue
							}
							epStart, epEnd, ok := catalog.ParseEpisodeSpan(s.state.Scan.SeasonEpisodes[ei].Episode)
							if !ok {
								continue
							}
							allCovered := true
							for ep := epStart; ep <= epEnd; ep++ {
								if !seasonExisting[ep] {
									allCovered = false
									break
								}
							}
							if allCovered {
								s.state.Scan.SeasonEpisodes[ei].Exists = true
							}
						}
					}
				}
			}
			s.broadcastLocked()
			s.mu.Unlock()
		}

		if err := os.MkdirAll(s.cfg.OutputDir, 0o755); err != nil {
			s.failExtractionAndNotify(opID, extCtx, scan, true, "Cannot prepare output directory: %v", err)
			return
		}
		for idx, job := range jobs {
			if extCtx.Err() != nil {
				s.failState(opID, "Extraction cancelled by user.")
				return
			}
			exists, err := plex.DestinationExists(s.cfg.OutputDir, job.rel)
			if err != nil {
				recordFailure(job, err)
				continue
			}
			if exists {
				s.addLog("Skipping already existing file: %s", job.rel)
				recordFile(idx, job, true)
				continue
			}

			s.mu.Lock()
			s.state.Progress.CurrentIndex = idx + 1
			s.state.Progress.CurrentTitle = job.label
			s.state.Progress.CurrentDest = job.rel
			s.state.Progress.TitlePercent = 0
			s.state.Message = fmt.Sprintf("Extracting (%d/%d): %s", idx+1, len(jobs), job.label)
			s.broadcastLocked()
			s.mu.Unlock()

			// Verify disc hasn't been swapped before starting this title.
			if fresh, err := s.drives.RefreshAfterEvent(extCtx, scan.Device, curSeq, scan.FSUUID); err != nil {
				s.failExtractionAndNotify(opID, extCtx, scan, true, "Stopped extraction: %v", err)
				return
			} else if fresh != nil {
				curSeq = fresh.DiskSeq
				scan.DiskSeq = fresh.DiskSeq
				dvdScan = nil
			}

			mkvIndex := job.title.Number
			if scan.NativeDVD {
				if dvdScan == nil {
					s.addLog("Mapping DVD titles with MakeMKV...")
					info, err := s.mkv.Info(extCtx, scan.Device)
					if err != nil {
						s.failExtractionAndNotify(opID, extCtx, scan, true, "MakeMKV DVD scan failed: %v", err)
						return
					}
					dvdScan = info.Titles
				}
				var aliasIDs []int
				if key := dvd.AliasKey(job.title); key != "" && aliases != nil {
					aliasIDs = aliases[key]
				}
				mapped, err := makemkv.MapDVDSource(job.title, aliasIDs, dvdScan)
				if err != nil {
					recordFailure(job, err)
					continue
				}
				mkvIndex = mapped.Number
			}

			if err := os.MkdirAll(s.cfg.StagingDir, 0o755); err != nil {
				recordFailure(job, err)
				continue
			}

			var swapErr error
			jobErr := func() error {
				staging, releaseLock, stagingID, err := s.createClaimedStagingDir()
				if err != nil {
					return err
				}
				defer s.cleanupStaging(staging, releaseLock, stagingID)

				s.addLog("Extracting MakeMKV title %d -> %s", mkvIndex, job.rel)
				out, err := s.mkv.ExtractMKV(extCtx, scan.Device, mkvIndex, staging, func(_, totPct float64, phaseMsg string) {
					overall := (float64(idx)*100.0 + totPct) / float64(len(jobs))
					s.mu.Lock()
					s.state.Progress.TitlePercent = totPct
					s.state.Progress.TotalPercent = overall
					if phaseMsg != "" {
						s.state.Message = fmt.Sprintf("(%d/%d) %s — %.1f%%", idx+1, len(jobs), job.label, totPct)
					}
					s.broadcastLocked()
					s.mu.Unlock()
				})
				if extCtx.Err() != nil {
					return extCtx.Err()
				}
				// Check disc swap after rip completes.
				if fresh, refErr := s.drives.RefreshAfterEvent(extCtx, scan.Device, curSeq, scan.FSUUID); refErr != nil {
					swapErr = refErr
					return refErr
				} else if fresh != nil {
					curSeq = fresh.DiskSeq
					scan.DiskSeq = fresh.DiskSeq
				}
				if err != nil {
					return err
				}
				if err := makemkv.ValidateExtractionOutput(out); err != nil {
					return err
				}
				mkvFile, err := findSingleMKV(staging)
				if err != nil {
					return err
				}
				if s.verifier != nil {
					if err := s.verifier.Verify(extCtx, mkvFile, job.title); err != nil {
						return fmt.Errorf("verification failed: %w", err)
					}
				}
				if extCtx.Err() != nil {
					return extCtx.Err()
				}
				return plex.PublishContext(extCtx, s.cfg.OutputDir, mkvFile, job.rel)
			}()
			if jobErr != nil {
				if swapErr != nil {
					s.failExtractionAndNotify(opID, extCtx, scan, true, "Discarded output: %v", swapErr)
					return
				}
				if extCtx.Err() != nil {
					s.failState(opID, "Extraction cancelled.")
					return
				}
				recordFailure(job, jobErr)
				continue
			}

			s.addLog("Saved %s", job.dest)
			recordFile(idx, job, false)
		}

		if extCtx.Err() != nil {
			s.failState(opID, "Extraction cancelled.")
			return
		}

		if hadOutcome && len(skippedItems) > 0 {
			s.mu.Lock()
			s.recordDiscEntriesLocked(scan, skippedItems, nil, false)
			s.mu.Unlock()
		}

		if failures > 0 {
			// Each failed job has already been logged.
			s.failExtractionAndNotify(opID, extCtx, scan, false, "Finished with %d failure(s). Completed files are safe.", failures)
			return
		}

		msg := fmt.Sprintf("Done! Saved %d file(s).", len(s.State().Progress.Completed))
		ejected, unverified := false, false
		if autoEject && scan.Device != "" && extCtx.Err() == nil {
			_, err := s.drives.RefreshAfterEvent(extCtx, scan.Device, curSeq, scan.FSUUID)
			if extCtx.Err() != nil {
				s.failState(opID, "Extraction cancelled.")
				return
			}
			if err != nil {
				unverified = true
				msg += " Disc identity could not be verified. Disc not ejected."
				s.addLog("Warning: skipping auto-eject: %v", err)
			} else if err := s.drives.Eject(extCtx, scan.Device); err != nil {
				if extCtx.Err() != nil {
					s.failState(opID, "Extraction cancelled.")
					return
				}
				s.addLog("Warning: auto-eject failed: %v", err)
			} else {
				s.addLog("Ejected %s", scan.Device)
				msg += " Disc ejected."
				ejected = true
			}
		}
		s.mu.Lock()
		if s.activeOpID == opID {
			s.activeCancel = nil
		}
		if ejected || unverified {
			s.lastSeenKey = ""
			s.scanSeq++
			s.state.Scan = nil
		}
		if s.cancelledOpID == opID || extCtx.Err() != nil {
			s.state.Phase = "error"
			s.state.Progress.Active = false
			s.state.Message = "Extraction cancelled."
			s.broadcastLocked()
			s.mu.Unlock()
			s.addLog("ERROR: Extraction cancelled.")
			return
		}
		s.state.Phase = "done"
		s.state.Progress.Active = false
		s.state.Progress.TotalPercent = 100
		s.state.Message = msg
		ev := s.buildNotifyEventLocked(scan, true, ejected, msg)
		s.broadcastLocked()
		s.mu.Unlock()
		s.notifyExtractionOutcome(ev)
	}()

	return nil
}

func discDisplayLabel(scan *model.DiscScan) string {
	if scan == nil {
		return ""
	}
	if s := strings.TrimSpace(scan.Label); s != "" {
		return s
	}
	if s := strings.TrimSpace(scan.QueryTitle); s != "" {
		return s
	}
	return strings.TrimSpace(scan.Device)
}

func (s *Service) buildNotifyEventLocked(scan *model.DiscScan, success, ejected bool, msg string) notify.Event {
	return notify.Event{
		Success:   success,
		DiscLabel: discDisplayLabel(scan),
		Completed: append([]string(nil), s.state.Progress.Completed...),
		Skipped:   append([]string(nil), s.state.Progress.Skipped...),
		Failed:    append([]string(nil), s.state.Progress.Failed...),
		Ejected:   ejected,
		Message:   msg,
	}
}

func (s *Service) failExtractionAndNotify(opID uint64, extCtx context.Context, scan *model.DiscScan, logError bool, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.mu.Lock()
	if s.activeOpID == opID {
		s.activeCancel = nil
	}
	if s.cancelledOpID == opID || extCtx.Err() != nil {
		s.state.Phase = "error"
		s.state.Progress.Active = false
		s.state.Message = "Extraction cancelled."
		s.broadcastLocked()
		s.mu.Unlock()
		s.addLog("ERROR: Extraction cancelled.")
		return
	}
	s.state.Phase = "error"
	s.state.Progress.Active = false
	s.state.Message = msg
	ev := s.buildNotifyEventLocked(scan, false, false, msg)
	s.broadcastLocked()
	s.mu.Unlock()
	if logError {
		s.addLog("ERROR: %s", msg)
	}
	s.notifyExtractionOutcome(ev)
}

func (s *Service) notifyExtractionOutcome(ev notify.Event) {
	if s.cfg.Notifier == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.baseCtx, notifyTimeout)
	defer cancel()
	if err := s.cfg.Notifier.Notify(ctx, ev); err != nil {
		s.addLog("Warning: Gotify notification failed: %v", err)
		return
	}
	s.addLog("Sent Gotify notification.")
}

func (s *Service) failState(opID uint64, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.addLog("ERROR: %s", msg)
	s.mu.Lock()
	if s.activeOpID == opID {
		s.activeCancel = nil
	}
	s.state.Phase = "error"
	s.state.Progress.Active = false
	s.state.Message = msg
	s.broadcastLocked()
	s.mu.Unlock()
}

// Cancel stops an active scan or extraction.
func (s *Service) Cancel() bool {
	s.mu.Lock()
	cancel := s.activeCancel
	if cancel != nil {
		s.cancelledOpID = s.activeOpID
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		s.addLog("Cancellation requested.")
		return true
	}
	return false
}

// Eject ejects the optical drive tray and clears current scan state.
func (s *Service) Eject(ctx context.Context) error {
	s.mu.Lock()
	if isBusyPhase(s.state.Phase) {
		s.mu.Unlock()
		return errors.New("cannot eject while scanning, extracting, or ejecting; cancel first")
	}
	dev := s.state.DrivePath
	if dev == "" && s.state.Scan != nil {
		dev = s.state.Scan.Device
	}
	prevPhase := s.state.Phase
	prevMsg := s.state.Message
	s.state.Phase = "ejecting"
	s.state.Message = "Ejecting disc..."
	s.broadcastLocked()
	s.mu.Unlock()

	restore := func() {
		s.mu.Lock()
		s.state.Phase = prevPhase
		s.state.Message = prevMsg
		s.broadcastLocked()
		s.mu.Unlock()
	}

	if dev == "" {
		props, err := s.drives.Detect(ctx, s.cfg.RequestedDev)
		if err != nil {
			restore()
			return err
		}
		dev = props.Device
	}
	if dev == "" {
		restore()
		return errors.New("no optical drive found to eject")
	}
	if err := s.drives.Eject(ctx, dev); err != nil {
		restore()
		return err
	}
	s.addLog("Ejected %s", dev)
	s.mu.Lock()
	s.scanSeq++
	s.dvdAliases = nil
	s.lastSeenKey = ""
	s.state.Phase = "idle"
	s.state.Scan = nil
	s.state.Progress = model.ProgressState{}
	s.state.Message = "Disc ejected. Insert the next disc..."
	s.broadcastLocked()
	s.mu.Unlock()
	return nil
}

func findSingleMKV(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	return singleMKVCandidate(dir, entries)
}

func singleMKVCandidate(dir string, entries []os.DirEntry) (string, error) {
	var mkvs []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".mkv") {
			info, err := e.Info()
			if err != nil {
				return "", fmt.Errorf("inspect extracted MKV %q: %w", e.Name(), err)
			}
			if info.Mode().IsRegular() {
				mkvs = append(mkvs, filepath.Join(dir, e.Name()))
			}
		}
	}
	if len(mkvs) != 1 {
		return "", fmt.Errorf("expected 1 extracted MKV in staging, found %d", len(mkvs))
	}
	return mkvs[0], nil
}

func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
