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
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	stagingDirPrefix  = ".disc-rip-"
	stagingInitPrefix = ".disc-rip-init-"
)

var (
	stagingDirNameRe           = regexp.MustCompile(`^\.disc-rip-[0-9]+$`)
	errNonDirStagingPath       = errors.New("refusing to remove non-directory or symlink staging path")
	errInvalidStagingDir       = errors.New("refusing to remove non-staging directory path")
	errStagingIdentityMismatch = errors.New("staging directory inode identity changed")
	errStagingBusy             = errors.New("staging directory is in use")
	errStagingLockUnsupported  = errors.New("staging directory locking is unsupported")
	stagingRetryBackoffs       = []time.Duration{0, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond}
)

type stagingIdentity struct {
	dev, ino                uint64
	valid, createdByService bool
}

// createClaimedStagingDir creates a staging dir invisible to sweeps until flock-locked,
// then renames it to .disc-rip-<digits> while holding the lock.
func (s *Service) createClaimedStagingDir() (string, func(), stagingIdentity, error) {
	initDir, err := os.MkdirTemp(s.cfg.StagingDir, stagingInitPrefix+"*")
	if err != nil {
		return "", nil, stagingIdentity{}, err
	}
	releaseLock, id, busy, lockErr := lockStagingDir(initDir, false)
	if lockErr != nil || busy {
		s.removeEmptyInitDir(initDir)
		if lockErr != nil {
			return "", nil, stagingIdentity{}, fmt.Errorf("staging directory invalid: %w", lockErr)
		}
		return "", nil, stagingIdentity{}, errStagingBusy
	}
	id.createdByService = id.valid

	var renameErr error
	for attempt := 0; attempt < 8; attempt++ {
		var b [8]byte
		_, _ = rand.Read(b[:])
		cand := filepath.Join(filepath.Dir(initDir), stagingDirPrefix+strconv.FormatUint(binary.LittleEndian.Uint64(b[:]), 10))
		if _, err := os.Lstat(cand); err == nil {
			renameErr = os.ErrExist
			continue
		}
		key := s.setActiveStaging(cand, true)
		if renameErr = os.Rename(initDir, cand); renameErr == nil {
			return key, releaseLock, id, nil
		}
		s.setActiveStaging(key, false)
		if !os.IsExist(renameErr) {
			break
		}
	}
	releaseLock()
	s.removeEmptyInitDir(initDir)
	return "", nil, stagingIdentity{}, renameErr
}

func (s *Service) removeEmptyInitDir(initDir string) {
	var lastErr error
	for _, delay := range stagingRetryBackoffs {
		if delay > 0 {
			time.Sleep(delay)
		}
		err := os.Remove(initDir)
		if err == nil || os.IsNotExist(err) {
			return
		}
		lastErr = err
		if isNonTransientCleanupErr(err) {
			break
		}
	}
	s.addLog("Warning: failed to remove temporary init directory %s: %v", initDir, lastErr)
}

// CleanupStaleStaging removes leftover top-level .disc-rip-<digits> dirs in StagingDir/OutputDir.
func (s *Service) CleanupStaleStaging() (int, []error) {
	if !s.cleanupMu.TryLock() {
		return 0, nil
	}
	defer s.cleanupMu.Unlock()
	removed, errs, _ := s.cleanupStaleStagingLocked(context.Background(), false)
	return removed, errs
}

func (s *Service) cleanupStaleStagingLocked(ctx context.Context, retrying bool) (removed int, errs []error, retry bool) {
	recordErr := func(err error) {
		// Startup skips filesystems without locking. A pending cleanup should report why it stopped.
		if errors.Is(err, os.ErrNotExist) || (!retrying && errors.Is(err, errStagingLockUnsupported)) {
			return
		}
		if !isNonTransientCleanupErr(err) {
			retry = true
		}
		if !errors.Is(err, errStagingBusy) {
			errs = append(errs, err)
		}
	}
roots:
	for _, root := range s.stagingSearchRoots() {
		if ctx.Err() != nil {
			break
		}
		rootInfo, err := os.Stat(root)
		if err != nil {
			recordErr(err)
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			recordErr(err)
			continue
		}
		for _, e := range entries {
			if ctx.Err() != nil {
				break roots
			}
			if !stagingDirNameRe.MatchString(e.Name()) || e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
				continue
			}
			fullPath := filepath.Join(root, e.Name())
			info, err := os.Lstat(fullPath)
			if err != nil {
				recordErr(err)
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !isOwnedByService(info, rootInfo) {
				continue
			}
			if s.overlapsConfiguredRoot(fullPath, info) || s.isActiveStaging(fullPath) {
				continue
			}
			if s.isStagingInUse(fullPath) {
				retry = true
				continue
			}
			unlock, id, busy, lockErr := lockStagingDir(fullPath, true)
			if lockErr != nil {
				recordErr(lockErr)
				continue
			}
			if busy {
				retry = true
				continue
			}
			unlock()
			if !identityMatchesFileInfo(id, info) {
				continue
			}
			if ctx.Err() != nil {
				break roots
			}
			if err := s.removeStaging(fullPath, id, false); err != nil {
				recordErr(err)
				continue
			}
			removed++
		}
	}
	if removed > 0 {
		s.addLog("Cleaned up %d leftover staging director(y/ies).", removed)
	}
	for _, err := range errs {
		s.addLog("Warning: leftover staging cleanup failed: %v", err)
	}
	return removed, errs, retry
}

func absClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func canonicalRootDir(dir string) string {
	if dir == "" {
		return ""
	}
	abs := absClean(dir)
	var tail []string
	for cur := abs; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{filepath.Clean(resolved)}, tail...)...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail, cur = append([]string{filepath.Base(cur)}, tail...), parent
	}
}

// canonicalStagingPath resolves symlinks only on the parent dir, never the leaf.
func canonicalStagingPath(path string) string {
	if path == "" {
		return ""
	}
	abs := absClean(path)
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(filepath.Clean(resolvedDir), filepath.Base(abs))
	}
	return abs
}

func (s *Service) overlapsConfiguredRoot(candidate string, candInfo os.FileInfo) bool {
	cands := [2]string{canonicalStagingPath(candidate), absClean(candidate)}
	for _, dir := range [2]string{s.cfg.StagingDir, s.cfg.OutputDir} {
		if dir == "" {
			continue
		}
		for _, root := range slices.Compact([]string{absClean(dir), canonicalRootDir(dir)}) {
			for _, cand := range cands {
				if rel, err := filepath.Rel(cand, root); err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
					return true
				}
			}
			if candInfo == nil {
				continue
			}
			for cur := root; ; {
				if ri, err := os.Stat(cur); err == nil && os.SameFile(candInfo, ri) {
					return true
				}
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
			}
		}
	}
	return false
}

func (s *Service) stagingSearchRoots() []string {
	a, b := canonicalRootDir(s.cfg.StagingDir), canonicalRootDir(s.cfg.OutputDir)
	if a == "" && b == "" {
		return nil
	}
	if a == "" {
		return []string{b}
	}
	if b == "" || a == b {
		return []string{a}
	}
	if ia, ea := os.Stat(a); ea == nil {
		if ib, eb := os.Stat(b); eb == nil && os.SameFile(ia, ib) {
			return []string{a}
		}
	}
	return []string{a, b}
}

func (s *Service) isActiveStaging(path string) bool {
	key := canonicalStagingPath(path)
	s.mu.RLock()
	_, ok := s.activeStaging[key]
	s.mu.RUnlock()
	return ok
}

func (s *Service) setActiveStaging(path string, active bool) string {
	key := canonicalStagingPath(path)
	s.mu.Lock()
	if active {
		if s.activeStaging == nil {
			s.activeStaging = make(map[string]struct{})
		}
		s.activeStaging[key] = struct{}{}
	} else {
		delete(s.activeStaging, path)
		delete(s.activeStaging, key)
	}
	s.mu.Unlock()
	return key
}

func (s *Service) cleanupStaging(path string, releaseLock func(), id stagingIdentity) {
	if releaseLock != nil {
		releaseLock()
	}
	key := canonicalStagingPath(path)
	err := s.removeStaging(key, id, true)
	s.setActiveStaging(path, false)
	if err != nil {
		if !isNonTransientCleanupErr(err) {
			s.retryStaleStaging.Store(true)
		}
		s.addLog("Warning: failed to remove staging directory %s: %v", key, err)
	}
}

func (s *Service) retryStaleStagingOnce() {
	if !s.retryStaleStaging.Load() || !s.cleanupMu.TryLock() {
		return
	}
	defer s.cleanupMu.Unlock()
	_ = s.retryStaleStagingLocked(s.baseCtx)
}

func (s *Service) retryStaleStagingLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.retryStaleStaging.Swap(false) {
		return nil
	}
	_, errs, retry := s.cleanupStaleStagingLocked(ctx, true)
	// A worker may also request another sweep while this one is running.
	if err := ctx.Err(); err != nil {
		retry = true
		errs = append(errs, err)
	}
	if retry {
		s.retryStaleStaging.Store(true)
		if len(errs) == 0 {
			return errStagingBusy
		}
	}
	return errors.Join(errs...)
}

func (s *Service) removeStaging(path string, id stagingIdentity, retry bool) error {
	if s.removeStagingFn != nil {
		return s.removeStagingFn(path)
	}
	if !retry {
		return removeStagingDirOnce(path, id)
	}
	var lastErr error
	for _, delay := range stagingRetryBackoffs {
		if delay > 0 {
			time.Sleep(delay)
		}
		err := removeStagingDirOnce(path, id)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if errors.Is(err, errStagingBusy) || isNonTransientCleanupErr(err) {
			return err
		}
		lastErr = err
	}
	return lastErr
}

func (s *Service) isStagingInUse(path string) bool {
	if s.isStagingInUseFn != nil {
		return s.isStagingInUseFn(path)
	}
	return isStagingDirInUseByProc(path)
}

func isNonTransientCleanupErr(err error) bool {
	return err != nil && (errors.Is(err, os.ErrPermission) || errors.Is(err, errNonDirStagingPath) ||
		errors.Is(err, errInvalidStagingDir) || errors.Is(err, errStagingIdentityMismatch) ||
		errors.Is(err, errStagingLockUnsupported) || isPlatformNonTransientCleanupErr(err))
}
