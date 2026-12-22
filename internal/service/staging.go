package service

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	stagingDirPrefix   = ".disc-rip-"
	stagingInitPrefix  = ".disc-rip-init-"
	maxPendingCleanups = 64
	maxPendingAttempts = 10
	maxRetryCooldown   = 5 * time.Minute
)

var (
	stagingDirNameRe           = regexp.MustCompile(`^\.disc-rip-[0-9]+$`)
	errNonDirStagingPath       = errors.New("refusing to remove non-directory or symlink staging path")
	errInvalidStagingDir       = errors.New("refusing to remove non-staging directory path")
	errStagingIdentityMismatch = errors.New("staging directory inode identity changed")
	errStagingBusy             = errors.New("staging directory is locked by another process")
	stagingRetryBackoffs       = []time.Duration{
		0,
		100 * time.Millisecond,
		250 * time.Millisecond,
		500 * time.Millisecond,
	}
)

type stagingIdentity struct {
	dev              uint64
	ino              uint64
	valid            bool
	createdByService bool
}

type pendingCleanup struct {
	identity  stagingIdentity
	attempts  int
	nextRetry time.Time
	inFlight  bool
}

// createClaimedStagingDir creates a fresh staging directory that is invisible to
// CleanupStaleStaging sweeps until exclusively flock-locked, then atomically renames
// it to .disc-rip-<digits> while holding the lock.
func (s *Service) createClaimedStagingDir() (string, func(), stagingIdentity, error) {
	initDir, err := os.MkdirTemp(s.cfg.StagingDir, stagingInitPrefix+"*")
	if err != nil {
		return "", nil, stagingIdentity{}, err
	}
	releaseLock, id, busy, permErr := lockStagingDir(initDir)
	if permErr != nil {
		_ = os.Remove(initDir)
		return "", nil, stagingIdentity{}, fmt.Errorf("staging directory invalid: %w", permErr)
	}
	if busy {
		_ = os.Remove(initDir)
		return "", nil, stagingIdentity{}, errStagingBusy
	}
	id.createdByService = id.valid

	parentDir := filepath.Dir(initDir)
	suffix := strings.TrimPrefix(filepath.Base(initDir), stagingInitPrefix)
	var finalKey string
	var renameErr error
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 || suffix == "" {
			suffix = randomDigits()
		}
		candidate := filepath.Join(parentDir, stagingDirPrefix+suffix)
		candKey := s.markActiveStaging(candidate)
		if err := renameDirNoReplace(initDir, candidate); err == nil {
			finalKey = candKey
			renameErr = nil
			break
		} else {
			s.unmarkActiveStaging(candKey)
			renameErr = err
			if !os.IsExist(err) {
				break
			}
		}
	}
	if renameErr != nil {
		releaseLock()
		_ = os.Remove(initDir)
		return "", nil, stagingIdentity{}, renameErr
	}

	return finalKey, releaseLock, id, nil
}

func randomDigits() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return strconv.FormatUint(binary.LittleEndian.Uint64(b[:]), 10)
}

// CleanupStaleStaging removes leftover .disc-rip-* staging directories left behind
// by prior crashes, restarts, or transient filesystem removal failures.
// Directories equal to or containing a configured root, currently active in this service,
// owned by another user, held open by a live makemkvcon/ffprobe process, or locked via
// flock by another instance are skipped.
func (s *Service) CleanupStaleStaging() (int, []error) {
	roots := s.stagingSearchRoots()
	protected := s.protectedRootPaths()
	removed := 0
	var errs []error

	for _, root := range roots {
		rootInfo, err := os.Stat(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			errs = append(errs, err)
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !stagingDirNameRe.MatchString(name) {
				continue
			}
			if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
				continue
			}
			fullPath := filepath.Join(root, name)
			if isProtectedRootOverlap(fullPath, protected) {
				continue
			}
			info, err := os.Lstat(fullPath)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				errs = append(errs, err)
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				continue
			}
			if !isOwnedByService(info, rootInfo) {
				continue
			}
			if s.isActiveStaging(fullPath) {
				continue
			}
			if s.isStagingInUse(fullPath) {
				continue
			}
			unlock, id, busy, lockErr := lockStagingDir(fullPath)
			if lockErr != nil || busy {
				continue
			}
			// Release this probe FD; removeStagingOnce re-acquires flock on the dirFD while deleting children.
			unlock()
			if !identityMatchesFileInfo(id, info) {
				continue
			}

			// Single non-sleeping pass on startup so persistent/stuck entries cannot stall startup.
			if err := s.removeStagingOnce(fullPath, id); err != nil {
				if errors.Is(err, errStagingBusy) {
					continue
				}
				errs = append(errs, err)
				if !isNonTransientCleanupErr(err) {
					s.enqueuePendingCleanup(fullPath, id)
				}
				continue
			}
			s.removePendingCleanup(fullPath)
			removed++
		}
	}

	if removed > 0 {
		s.addLog("Cleaned up %d leftover staging director(y/ies).", removed)
	}
	for _, err := range errs {
		s.addLog("Warning: leftover staging cleanup failed: %v", err)
	}
	return removed, errs
}

// canonicalRootDir resolves a configured root directory (StagingDir or OutputDir),
// resolving symlinks on the longest existing ancestor prefix so non-existent leaves
// under a symlinked parent still canonicalize consistently.
func canonicalRootDir(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{filepath.Clean(resolved)}, tail...)
			return filepath.Join(parts...)
		}
	}
}

// canonicalStagingPath canonicalizes a staging directory path by resolving symlinks
// ONLY on the parent directory and rejoining the leaf basename verbatim. It must
// never dereference a leaf symlink so O_NOFOLLOW protection cannot be bypassed.
func canonicalStagingPath(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	abs = filepath.Clean(abs)
	dir := filepath.Dir(abs)
	base := filepath.Base(abs)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(filepath.Clean(resolvedDir), base)
	}
	return abs
}

func (s *Service) protectedRootPaths() []string {
	var paths []string
	add := func(dir string) {
		if dir == "" {
			return
		}
		if abs, err := filepath.Abs(dir); err == nil {
			paths = append(paths, filepath.Clean(abs))
		}
		canon := canonicalRootDir(dir)
		if canon != "" {
			paths = append(paths, canon)
		}
	}
	add(s.cfg.StagingDir)
	add(s.cfg.OutputDir)
	return paths
}

func isProtectedRootOverlap(candidate string, protectedRoots []string) bool {
	canonCand := canonicalStagingPath(candidate)
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		absCand = filepath.Clean(candidate)
	}
	absCand = filepath.Clean(absCand)
	for _, root := range protectedRoots {
		if pathEqualsOrContains(canonCand, root) || pathEqualsOrContains(absCand, root) {
			return true
		}
	}
	return false
}

func pathEqualsOrContains(ancestor, target string) bool {
	if ancestor == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(ancestor, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s *Service) stagingSearchRoots() []string {
	var roots []string
	var infos []os.FileInfo
	add := func(dir string) {
		if dir == "" {
			return
		}
		canon := canonicalRootDir(dir)
		info, statErr := os.Stat(canon)
		for i, existing := range roots {
			if existing == canon {
				return
			}
			if statErr == nil && infos[i] != nil && os.SameFile(infos[i], info) {
				return
			}
		}
		roots = append(roots, canon)
		if statErr == nil {
			infos = append(infos, info)
		} else {
			infos = append(infos, nil)
		}
	}
	add(s.cfg.StagingDir)
	add(s.cfg.OutputDir)
	return roots
}

func (s *Service) isActiveStaging(path string) bool {
	key := canonicalStagingPath(path)
	s.mu.RLock()
	_, active := s.activeStaging[key]
	s.mu.RUnlock()
	return active
}

func (s *Service) markActiveStaging(path string) string {
	key := canonicalStagingPath(path)
	s.mu.Lock()
	s.activeStaging[key] = struct{}{}
	s.mu.Unlock()
	return key
}

func (s *Service) unmarkActiveStaging(path string) {
	key := canonicalStagingPath(path)
	s.mu.Lock()
	delete(s.activeStaging, path)
	delete(s.activeStaging, key)
	s.mu.Unlock()
}

func (s *Service) initialPendingCooldown() time.Duration {
	if s.cfg.PollInterval > 0 && s.cfg.PollInterval < 3*time.Second {
		return s.cfg.PollInterval
	}
	return 3 * time.Second
}

func (s *Service) pendingBackoff(attempts int) time.Duration {
	d := s.initialPendingCooldown()
	for i := 1; i < attempts && d < maxRetryCooldown; i++ {
		d *= 2
		if d > maxRetryCooldown {
			return maxRetryCooldown
		}
	}
	return d
}

func (s *Service) enqueuePendingCleanupLocked(key string, id stagingIdentity, now time.Time) {
	if _, exists := s.pendingCleanups[key]; exists {
		return
	}
	if len(s.pendingCleanups) >= maxPendingCleanups {
		return
	}
	s.pendingCleanups[key] = &pendingCleanup{
		identity:  id,
		nextRetry: now.Add(s.initialPendingCooldown()),
	}
}

func (s *Service) enqueuePendingCleanup(path string, id stagingIdentity) {
	key := canonicalStagingPath(path)
	s.mu.Lock()
	s.enqueuePendingCleanupLocked(key, id, time.Now())
	s.mu.Unlock()
}

func (s *Service) removePendingCleanup(path string) {
	key := canonicalStagingPath(path)
	s.mu.Lock()
	delete(s.pendingCleanups, path)
	delete(s.pendingCleanups, key)
	s.mu.Unlock()
}

func (s *Service) cleanupStaging(path string, releaseLock func(), id stagingIdentity) {
	if releaseLock != nil {
		releaseLock()
	}
	key := canonicalStagingPath(path)
	err := s.removeStagingWithRetries(key, id)
	s.mu.Lock()
	delete(s.activeStaging, path)
	delete(s.activeStaging, key)
	if err != nil && !isNonTransientCleanupErr(err) {
		s.enqueuePendingCleanupLocked(key, id, time.Now())
	} else {
		delete(s.pendingCleanups, path)
		delete(s.pendingCleanups, key)
	}
	s.mu.Unlock()
	if err != nil {
		s.addLog("Warning: failed to remove staging directory %s: %v", key, err)
	}
}

// RetryPendingCleanups retries removing staging directories created by this service
// whose immediate cleanup failed, respecting cancellation via context.Background().
func (s *Service) RetryPendingCleanups() int {
	return s.retryPendingCleanups(context.Background(), true)
}

// RetryPendingCleanupsContext performs a single non-sleeping cleanup pass over pending
// staging directories, stopping promptly if ctx is cancelled.
func (s *Service) RetryPendingCleanupsContext(ctx context.Context) int {
	return s.retryPendingCleanups(ctx, true)
}

func (s *Service) retryPendingCleanups(ctx context.Context, force bool) int {
	if ctx.Err() != nil {
		return 0
	}
	now := time.Now()
	s.mu.Lock()
	if len(s.pendingCleanups) == 0 {
		s.mu.Unlock()
		return 0
	}
	type pendingItem struct {
		path string
		id   stagingIdentity
	}
	var items []pendingItem
	for p, entry := range s.pendingCleanups {
		if entry.inFlight {
			continue
		}
		if _, active := s.activeStaging[p]; active {
			continue
		}
		if !force && now.Before(entry.nextRetry) {
			continue
		}
		entry.inFlight = true
		items = append(items, pendingItem{path: p, id: entry.identity})
	}
	s.mu.Unlock()

	if len(items) == 0 {
		return 0
	}

	releaseRemaining := func(fromIdx int) {
		s.mu.Lock()
		for _, rem := range items[fromIdx:] {
			if entry, ok := s.pendingCleanups[rem.path]; ok {
				entry.inFlight = false
			}
		}
		s.mu.Unlock()
	}

	protected := s.protectedRootPaths()
	removed := 0
	for i, item := range items {
		p := item.path
		if ctx.Err() != nil {
			releaseRemaining(i)
			return removed
		}
		if isProtectedRootOverlap(p, protected) {
			s.removePendingCleanup(p)
			continue
		}
		if s.isActiveStaging(p) || s.isStagingInUse(p) {
			s.deferPendingEntry(p)
			continue
		}
		unlock, lockID, busy, permErr := lockStagingDir(p)
		if permErr != nil {
			s.removePendingCleanup(p)
			if !errors.Is(permErr, os.ErrNotExist) {
				s.addLog("Warning: skipping leftover staging directory %s: %v", p, permErr)
			}
			continue
		}
		if busy {
			s.deferPendingEntry(p)
			continue
		}
		unlock()

		if item.id.valid && lockID.valid && (lockID.dev != item.id.dev || lockID.ino != item.id.ino) {
			s.removePendingCleanup(p)
			s.addLog("Warning: skipping replaced staging directory %s: %v", p, errStagingIdentityMismatch)
			continue
		}

		err := s.removeStagingOnce(p, item.id)
		if err == nil {
			s.removePendingCleanup(p)
			removed++
			s.addLog("Removed leftover staging directory %s", p)
			continue
		}
		if errors.Is(err, errStagingBusy) {
			s.deferPendingEntry(p)
			continue
		}

		var giveUp bool
		s.mu.Lock()
		if entry, ok := s.pendingCleanups[p]; ok {
			entry.inFlight = false
			entry.attempts++
			if isNonTransientCleanupErr(err) || entry.attempts >= maxPendingAttempts {
				delete(s.pendingCleanups, p)
				giveUp = true
			} else {
				entry.nextRetry = time.Now().Add(s.pendingBackoff(entry.attempts))
			}
		}
		s.mu.Unlock()
		if giveUp {
			s.addLog("Warning: giving up on removing leftover staging directory %s: %v", p, err)
		}
	}
	return removed
}

func (s *Service) deferPendingEntry(path string) {
	s.mu.Lock()
	if entry, ok := s.pendingCleanups[path]; ok {
		entry.inFlight = false
		entry.nextRetry = time.Now().Add(s.initialPendingCooldown())
	}
	s.mu.Unlock()
}

func (s *Service) removeStagingOnce(path string, id stagingIdentity) error {
	if s.removeStagingFn != nil {
		return s.removeStagingFn(path)
	}
	return removeStagingDirOnce(path, id)
}

func (s *Service) removeStagingWithRetries(path string, id stagingIdentity) error {
	if s.removeStagingFn != nil {
		return s.removeStagingFn(path)
	}
	return removeStagingDirWithID(path, id, s.cleanupSleep)
}

func (s *Service) isStagingInUse(path string) bool {
	if s.isStagingInUseFn != nil {
		return s.isStagingInUseFn(path)
	}
	return isStagingDirInUseByProc(path)
}

// removeStagingDir removes a temporary staging directory using FD-anchored removal
// with short backoff retries for transient filesystem errors (e.g. SMB/NFS EBUSY/ENOTEMPTY).
func removeStagingDir(path string, sleep func(time.Duration)) error {
	return removeStagingDirWithID(path, stagingIdentity{}, sleep)
}

func removeStagingDirWithID(path string, id stagingIdentity, sleep func(time.Duration)) error {
	if path == "" {
		return nil
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	var lastErr error
	for _, delay := range stagingRetryBackoffs {
		if delay > 0 {
			sleep(delay)
		}
		err := removeStagingDirOnce(path, id)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		lastErr = err
		if errors.Is(err, errStagingBusy) || isNonTransientCleanupErr(err) {
			return err
		}
	}
	return lastErr
}

func isNonTransientCleanupErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrPermission) ||
		errors.Is(err, errNonDirStagingPath) ||
		errors.Is(err, errInvalidStagingDir) ||
		errors.Is(err, errStagingIdentityMismatch) ||
		isPlatformNonTransientCleanupErr(err)
}
