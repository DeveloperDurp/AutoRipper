package service

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

const stagingDirPrefix = ".disc-rip-"

var (
	stagingDirNameRe     = regexp.MustCompile(`^\.disc-rip-[0-9]+$`)
	stagingRetryBackoffs = []time.Duration{
		0,
		100 * time.Millisecond,
		250 * time.Millisecond,
		500 * time.Millisecond,
		1 * time.Second,
	}
)

// CleanupStaleStaging removes leftover .disc-rip-* staging directories left behind
// by prior crashes, restarts, or transient filesystem removal failures.
// Directories currently active in this service, held open by a live makemkvcon/ffprobe
// process, or locked via flock by another instance are skipped.
func (s *Service) CleanupStaleStaging() (int, []error) {
	roots := s.stagingSearchRoots()
	removed := 0
	var errs []error

	for _, root := range roots {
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
			if s.isActiveStaging(fullPath) {
				continue
			}
			if s.isStagingInUse(fullPath) {
				continue
			}
			unlock, busy := lockStagingDir(fullPath)
			if busy {
				continue
			}
			// Always release the directory FD before attempting removal (important on SMB/NFS).
			unlock()

			if err := s.removeStaging(fullPath); err != nil {
				errs = append(errs, err)
				s.mu.Lock()
				s.pendingCleanups[fullPath] = struct{}{}
				s.mu.Unlock()
				continue
			}
			s.mu.Lock()
			delete(s.pendingCleanups, fullPath)
			s.mu.Unlock()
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

func (s *Service) stagingSearchRoots() []string {
	var roots []string
	add := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if !slices.Contains(roots, clean) {
			roots = append(roots, clean)
		}
	}
	add(s.cfg.StagingDir)
	add(s.cfg.OutputDir)
	return roots
}

func (s *Service) isActiveStaging(path string) bool {
	clean := filepath.Clean(path)
	s.mu.RLock()
	_, active := s.activeStaging[clean]
	s.mu.RUnlock()
	return active
}

func (s *Service) markActiveStaging(path string) {
	clean := filepath.Clean(path)
	s.mu.Lock()
	s.activeStaging[clean] = struct{}{}
	s.mu.Unlock()
}

func (s *Service) cleanupStaging(path string, releaseLock func()) {
	if releaseLock != nil {
		releaseLock()
	}
	clean := filepath.Clean(path)
	err := s.removeStaging(clean)
	s.mu.Lock()
	delete(s.activeStaging, clean)
	if err != nil {
		s.pendingCleanups[clean] = struct{}{}
	} else {
		delete(s.pendingCleanups, clean)
	}
	s.mu.Unlock()
	if err != nil {
		s.addLog("Warning: failed to remove staging directory %s: %v", clean, err)
	}
}

// RetryPendingCleanups retries removing staging directories created by this service
// whose immediate cleanup failed (e.g. due to transient SMB/NFS EBUSY/ENOTEMPTY).
func (s *Service) RetryPendingCleanups() int {
	s.mu.RLock()
	if len(s.pendingCleanups) == 0 {
		s.mu.RUnlock()
		return 0
	}
	paths := make([]string, 0, len(s.pendingCleanups))
	for p := range s.pendingCleanups {
		if _, active := s.activeStaging[p]; !active {
			paths = append(paths, p)
		}
	}
	s.mu.RUnlock()

	removed := 0
	for _, p := range paths {
		if s.isActiveStaging(p) || s.isStagingInUse(p) {
			continue
		}
		unlock, busy := lockStagingDir(p)
		if busy {
			continue
		}
		unlock()

		if err := s.removeStaging(p); err == nil {
			s.mu.Lock()
			delete(s.pendingCleanups, p)
			s.mu.Unlock()
			removed++
			s.addLog("Removed leftover staging directory %s", p)
		}
	}
	return removed
}

func (s *Service) removeStaging(path string) error {
	if s.removeStagingFn != nil {
		return s.removeStagingFn(path)
	}
	return removeStagingDir(path, s.cleanupSleep)
}

func (s *Service) isStagingInUse(path string) bool {
	if s.isStagingInUseFn != nil {
		return s.isStagingInUseFn(path)
	}
	return isStagingDirInUseByProc(path)
}

// removeStagingDir removes a temporary staging directory with retries, a path-based
// fallback that avoids holding open parent/dir FDs during unlink/rmdir (helpful on
// SMB/CIFS and FUSE mounts), and best-effort chmod relaxation on permission errors.
func removeStagingDir(path string, sleep func(time.Duration)) error {
	if path == "" {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	// Never recurse into a symlink.
	if info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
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
		if err := os.RemoveAll(path); err == nil || os.IsNotExist(err) {
			return nil
		} else {
			lastErr = err
		}

		// Fallback: remove children bottom-up after closing directory FDs, relaxing
		// restrictive permissions along the way without following symlinks.
		if err := removeTreeWithoutOpenDirFD(path); err == nil || os.IsNotExist(err) {
			return nil
		} else {
			lastErr = err
		}
	}
	return lastErr
}

func removeTreeWithoutOpenDirFD(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			if errors.Is(err, os.ErrPermission) && info.Mode()&os.ModeSymlink == 0 {
				_ = os.Chmod(path, 0o600)
				if retryErr := os.Remove(path); retryErr == nil || os.IsNotExist(retryErr) {
					return nil
				}
			}
			return err
		}
		return nil
	}

	if info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(path, info.Mode().Perm()|0o700)
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		if errors.Is(err, os.ErrPermission) {
			_ = os.Chmod(path, 0o700)
			entries, err = os.ReadDir(path)
		}
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
	}

	var firstErr error
	for _, e := range entries {
		child := filepath.Join(path, e.Name())
		if err := removeTreeWithoutOpenDirFD(child); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		if errors.Is(err, os.ErrPermission) {
			_ = os.Chmod(path, 0o700)
			if retryErr := os.Remove(path); retryErr == nil || os.IsNotExist(retryErr) {
				return nil
			}
		}
		if firstErr != nil {
			return firstErr
		}
		return err
	}
	return nil
}
