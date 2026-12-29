package drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

const (
	// Linux CDROM ioctl constants (<linux/cdrom.h>).
	cdromEject       = 0x5309
	cdromDriveStatus = 0x5326

	statusNoInfo   = 0
	statusNoDisc   = 1
	statusTrayOpen = 2
	statusNotReady = 3
	statusDiscOK   = 4

	maxUnreadableProbeAttempts = 3
	failedProbeRetryDelay      = time.Minute
	defaultEventsPollPath      = "/sys/module/block/parameters/events_dfl_poll_msecs"
)

var (
	ErrNoDisc         = errors.New("no disc detected")
	ErrTrayOpen       = errors.New("optical drive tray is open")
	ErrDriveNotReady  = errors.New("optical drive is not ready")
	ErrDiscUnreadable = errors.New("disc present, but filesystem could not be read")
	ErrMultipleDisc   = errors.New("multiple optical drives have discs; specify a drive")
	ErrDriveBusy      = errors.New("optical drive is busy")
	ErrDiscChanged    = errors.New("disc changed during operation")
)

// Manager abstracts Linux optical drive probing, safety checks, and ejection.
type Manager interface {
	Detect(ctx context.Context, requested string) (model.DriveProps, error)
	CheckBusy(dev string) error
	RefreshAfterEvent(ctx context.Context, dev, oldSeq, oldUUID string) (*model.DriveProps, error)
	Eject(ctx context.Context, dev string) error
}

type probeCacheEntry struct {
	diskSeq            string
	props              model.DriveProps
	fromUdev           bool
	monitored          bool
	unreadableAttempts int
	rejectedUUIDs      []string
	volumeFailures     int
	volumeRetryAfter   time.Time
	probeFailures      int
	probeErr           error
	retryAfter         time.Time
}

// Keep the udev sequence for comparing hints, but never let it authorize
// RefreshAfterEvent's fast path, even if sysfs recovers between calls.
func (entry probeCacheEntry) detectedProps(monitoredSeq bool) model.DriveProps {
	if entry.fromUdev || !monitoredSeq {
		entry.props.DiskSeq = ""
	}
	return entry.props
}

// LinuxManager implements Manager using /dev/sr*, udevadm, blkid, sysfs, and ioctl.
type LinuxManager struct {
	sleep              func(time.Duration) // Optional test hook. Default waits are cancellable.
	now                func() time.Time
	globDevs           func() []string
	driveStatus        func(string) (int, error)
	diskSeqFn          func(string) (string, error)
	eventPollEnabledFn func(string) bool
	udevPropsFn        func(context.Context, string) map[string]string
	blkidFn            func(context.Context, string) (map[string]string, error)
	volumeSetFn        func(string) (string, error)

	mu         sync.Mutex
	cacheGen   uint64
	probeCache map[string]probeCacheEntry
}

func (m *LinuxManager) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func driveStatus(dev string) (int, error) {
	return cdromIoctl(dev, cdromDriveStatus)
}

func cdromIoctl(dev string, req uintptr) (int, error) {
	f, err := os.OpenFile(dev, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return statusNoInfo, err
	}
	defer f.Close()
	r1, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, 0)
	if errno != 0 {
		return statusNoInfo, errno
	}
	return int(r1), nil
}

func (m *LinuxManager) diskSeq(dev string) (string, error) {
	if m.diskSeqFn != nil {
		return m.diskSeqFn(dev)
	}
	b, err := os.ReadFile(filepath.Join(sysBlockDir(dev), "diskseq"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// InvalidateCache clears cached probe metadata for dev (or all devices when dev == "").
func (m *LinuxManager) InvalidateCache(dev string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cacheGen++
	if m.probeCache == nil {
		return
	}
	if dev == "" {
		clear(m.probeCache)
		return
	}
	delete(m.probeCache, dev)
	if resolved, err := filepath.EvalSymlinks(dev); err == nil && resolved != "" {
		delete(m.probeCache, resolved)
	}
}

func (m *LinuxManager) getCachedProbe(dev string) (probeCacheEntry, bool, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.probeCache[dev]
	return entry, ok, m.cacheGen
}

func (m *LinuxManager) clearMonitored(dev string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.probeCache[dev]; ok && e.monitored {
		e.monitored = false
		m.probeCache[dev] = e
	}
}

func (m *LinuxManager) setCachedProbeIfGen(dev string, gen uint64, entry probeCacheEntry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cacheGen != gen {
		return
	}
	if m.probeCache == nil {
		m.probeCache = make(map[string]probeCacheEntry)
	}
	m.probeCache[dev] = entry
}

func (m *LinuxManager) pruneMissingCache(present []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for dev := range m.probeCache {
		if !slices.Contains(present, dev) {
			delete(m.probeCache, dev)
		}
	}
}

func (m *LinuxManager) kernelEventPollingEnabled(dev string) bool {
	if m.eventPollEnabledFn != nil {
		return m.eventPollEnabledFn(dev)
	}
	return hasMediaEventMonitoring(sysBlockDir(dev), defaultEventsPollPath)
}

// hasMediaEventMonitoring reports whether the Linux block layer automatically tracks
// media_change events (and therefore bumps sysfs diskseq on eject/insert without
// userspace issuing SCSI commands that wake an idle optical drive).
func hasMediaEventMonitoring(sysDir, defaultPollPath string) bool {
	if b, err := os.ReadFile(filepath.Join(sysDir, "events_async")); err == nil {
		if slices.Contains(strings.Fields(string(b)), "media_change") {
			return true
		}
	}
	b, err := os.ReadFile(filepath.Join(sysDir, "events"))
	if err != nil || !slices.Contains(strings.Fields(string(b)), "media_change") {
		return false
	}
	pollBytes, err := os.ReadFile(filepath.Join(sysDir, "events_poll_msecs"))
	if err != nil {
		return false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(pollBytes)))
	if err != nil {
		return false
	}
	if v > 0 {
		return true
	}
	if v == 0 {
		return false
	}
	// Negative values (typically -1) inherit the global block module default.
	dflBytes, err := os.ReadFile(defaultPollPath)
	if err != nil {
		return false
	}
	dv, err := strconv.Atoi(strings.TrimSpace(string(dflBytes)))
	return err == nil && dv > 0
}

// sysBlockDir resolves the sysfs block directory for dev using its major:minor device number
// (/sys/dev/block/<major>:<minor>), falling back to /sys/block/<basename>. Using major:minor
// ensures sysfs lookups work even when a container remaps host /dev/sr1 to /dev/sr0.
func sysBlockDir(dev string) string {
	if info, err := os.Stat(dev); err == nil && info.Mode()&os.ModeDevice != 0 {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			maj, min := linuxDevMajorMinor(uint64(st.Rdev))
			p := filepath.Join("/sys/dev/block", fmt.Sprintf("%d:%d", maj, min))
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return filepath.Join("/sys/block", filepath.Base(dev))
}

// linuxDevMajorMinor decodes Linux dev_t into (major, minor) per <sys/sysmacros.h>.
func linuxDevMajorMinor(rdev uint64) (uint32, uint32) {
	major := uint32(((rdev >> 8) & 0x00000fff) | ((rdev >> 32) & 0xfffff000))
	minor := uint32((rdev & 0x000000ff) | ((rdev >> 12) & 0xffffff00))
	return major, minor
}

func checkMakeMKV(procRoot, dev string) error {
	drive, err := os.Stat(dev)
	if err != nil {
		return err
	}
	entries, _ := filepath.Glob(filepath.Join(procRoot, "[0-9]*"))
	for _, proc := range entries {
		comm, err := os.ReadFile(filepath.Join(proc, "comm"))
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(comm)), "makemkvcon") {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(proc, "fd"))
		if err != nil {
			continue
		}
		var output string
		var usesDrive bool
		for _, fd := range fds {
			path := filepath.Join(proc, "fd", fd.Name())
			if target, err := os.Readlink(path); err == nil && strings.HasSuffix(strings.ToLower(target), ".mkv") {
				output = filepath.Base(target)
			} else if !usesDrive {
				usesDrive = matchesDrive(dev, drive, path)
			}
		}
		if usesDrive && output != "" {
			return fmt.Errorf("%w: MakeMKV is currently writing %s", ErrDriveBusy, output)
		}
	}
	return nil
}

func (m *LinuxManager) CheckBusy(dev string) error {
	if err := checkMakeMKV("/proc", dev); err != nil {
		return err
	}
	statPath := filepath.Join(sysBlockDir(dev), "stat")
	b, err := os.ReadFile(statPath)
	if err != nil {
		return err
	}
	fields := strings.Fields(string(b))
	if len(fields) >= 9 {
		if inflight, err := strconv.Atoi(fields[8]); err == nil && inflight > 0 {
			return fmt.Errorf("%w: %s has %d in-flight I/O operations", ErrDriveBusy, dev, inflight)
		}
	}
	return nil
}

func matchesDrive(dev string, drive os.FileInfo, fd string) bool {
	info, err := os.Stat(fd)
	if err != nil {
		return false
	}
	if os.SameFile(drive, info) {
		return true
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0 {
		dst, ok := drive.Sys().(*syscall.Stat_t)
		return ok && drive.Mode()&os.ModeDevice != 0 && drive.Mode()&os.ModeCharDevice == 0 && dst.Rdev == st.Rdev
	}
	// MakeMKV can use the matching SCSI generic node instead of the block node.
	if info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	maj, min := linuxDevMajorMinor(uint64(st.Rdev))
	sg, _ := os.Stat(fmt.Sprintf("/sys/dev/char/%d:%d/device", maj, min))
	sr, _ := os.Stat(filepath.Join(sysBlockDir(dev), "device"))
	return sg != nil && sr != nil && os.SameFile(sg, sr)
}

func (m *LinuxManager) Detect(ctx context.Context, requested string) (model.DriveProps, error) {
	if err := ctx.Err(); err != nil {
		return model.DriveProps{}, err
	}
	var devs []string
	if requested != "" {
		resolved, err := filepath.EvalSymlinks(requested)
		if err != nil {
			resolved = requested
		}
		devs = []string{resolved}
	} else {
		if m.globDevs != nil {
			devs = m.globDevs()
		} else {
			devs, _ = filepath.Glob("/dev/sr[0-9]*")
		}
		m.pruneMissingCache(devs)
	}

	var found []model.DriveProps
	var openTrays []string
	var notReady []string
	var unreadable []string
	var probeErrors []error
	for _, dev := range devs {
		if err := ctx.Err(); err != nil {
			return model.DriveProps{}, err
		}
		props, status, statusErr := m.probeDevice(ctx, dev)
		if props.HasMedia {
			found = append(found, props)
			continue
		}
		if requested != "" {
			dev = requested
		}
		if statusErr != nil {
			probeErrors = append(probeErrors, fmt.Errorf("probe %s: %w", dev, statusErr))
			continue
		}
		switch status {
		case statusTrayOpen:
			openTrays = append(openTrays, dev)
		case statusDiscOK:
			unreadable = append(unreadable, dev)
		case statusNoDisc:
		default:
			notReady = append(notReady, dev)
		}
	}
	if err := ctx.Err(); err != nil {
		return model.DriveProps{}, err
	}
	if len(found) == 0 {
		if len(probeErrors) > 0 {
			return model.DriveProps{}, errors.Join(probeErrors...)
		}
		if len(devs) == 0 {
			return model.DriveProps{}, fmt.Errorf("%w (no optical drives found)", ErrNoDisc)
		}
		if len(notReady) > 0 {
			return model.DriveProps{}, fmt.Errorf("%w (%s)", ErrDriveNotReady, strings.Join(notReady, ", "))
		}
		if len(openTrays) > 0 {
			return model.DriveProps{}, fmt.Errorf("%w (%s)", ErrTrayOpen, strings.Join(openTrays, ", "))
		}
		if len(unreadable) > 0 {
			return model.DriveProps{}, fmt.Errorf("%w (%s)", ErrDiscUnreadable, strings.Join(unreadable, ", "))
		}
		if requested != "" {
			return model.DriveProps{}, fmt.Errorf("%w in %s", ErrNoDisc, requested)
		}
		return model.DriveProps{}, fmt.Errorf("%w in any optical drive", ErrNoDisc)
	}
	if len(found) > 1 {
		var names []string
		for _, f := range found {
			names = append(names, f.Device)
		}
		return model.DriveProps{}, fmt.Errorf("%w: %s", ErrMultipleDisc, strings.Join(names, ", "))
	}
	return found[0], nil
}

func (m *LinuxManager) probeDevice(ctx context.Context, dev string) (model.DriveProps, int, error) {
	curSeq, _ := m.diskSeq(dev)
	cached, hasCache, gen := m.getCachedProbe(dev)
	monitoredSeq := curSeq != "" && m.kernelEventPollingEnabled(dev)
	if !monitoredSeq {
		m.clearMonitored(dev)
		cached.monitored = false
	}
	seqMatchesCache := hasCache && monitoredSeq && cached.monitored && cached.diskSeq == curSeq

	// Monitored diskseq tracks eject/insert without waking the drive. Direct
	// probes can skip even udevadm. For udev-backed and negative entries we
	// must still check the asynchronous udev database for late media updates.
	if seqMatchesCache && !cached.fromUdev && cached.props.HasMedia {
		return m.cachedMedia(ctx, cached, gen, monitoredSeq)
	}

	udev := m.udevMedia(ctx, dev)
	if err := ctx.Err(); err != nil {
		return model.DriveProps{}, statusNoInfo, err
	}
	props := udev
	fromUdev := udev.HasMedia
	// udevadm combines current kernel properties with asynchronous database
	// values. Even a matching DISKSEQ can accompany the previous disc's UUID.
	// Probe each new monitored generation directly. A successful empty read
	// can accept a late udev hint, but a failed probe must retry independently.
	if monitoredSeq {
		fromUdev = fromUdev && seqMatchesCache && cached.probeErr == nil &&
			UsableUUID(props.FSUUID) && !slices.Contains(cached.rejectedUUIDs, props.FSUUID) &&
			(props.DiskSeq == "" || props.DiskSeq == curSeq)
	} else if fromUdev && curSeq != "" {
		if props.DiskSeq != "" && props.DiskSeq != curSeq {
			return model.DriveProps{}, statusNotReady, ErrDriveNotReady
		}
		fromUdev = !hasCache || (cached.probeErr == nil && cached.diskSeq == curSeq &&
			sameCachedMedia(cached.props, props, false))
	}
	if fromUdev && cached.diskSeq == curSeq && cached.props.HasMedia && sameCachedMedia(cached.props, props, seqMatchesCache) {
		return m.cachedMedia(ctx, cached, gen, monitoredSeq)
	}

	if !fromUdev {
		if seqMatchesCache && cached.unreadableAttempts >= maxUnreadableProbeAttempts {
			return model.DriveProps{}, statusDiscOK, nil
		}
		if seqMatchesCache && cached.probeErr != nil && m.nowTime().Before(cached.retryAfter) {
			return model.DriveProps{}, statusDiscOK, cached.probeErr
		}
		var status int
		var err error
		props, status, err = m.directProbe(ctx, dev)
		if status == statusDiscOK && !props.HasMedia && monitoredSeq && udev.HasMedia && udev.IsDVD && !UsableUUID(udev.FSUUID) && ctx.Err() == nil {
			// A readable PVD can independently establish an anonymous DVD.
			// Do not carry over any database identity or format flags.
			dvd := probeCacheEntry{diskSeq: curSeq, monitored: true, props: model.DriveProps{Device: dev, DiskSeq: curSeq, HasMedia: true}}
			m.readVolume(&dvd)
			if dvd.props.IsDVD {
				return m.finishProbe(ctx, dvd, gen, true, monitoredSeq)
			}
		}
		if err != nil || status != statusDiscOK {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return model.DriveProps{}, status, ctxErr
			}
			// Preserve blkid errors without reopening a stable disc every poll.
			if monitoredSeq && status == statusDiscOK {
				failure := probeCacheEntry{diskSeq: curSeq, monitored: true, probeErr: err, probeFailures: 1}
				if seqMatchesCache {
					failure.probeFailures += cached.probeFailures
					failure.unreadableAttempts = cached.unreadableAttempts
					failure.rejectedUUIDs = cached.rejectedUUIDs
				}
				if failure.probeFailures >= maxUnreadableProbeAttempts {
					failure.retryAfter = m.nowTime().Add(failedProbeRetryDelay)
				}
				m.setCachedProbeIfGen(dev, gen, failure)
				return model.DriveProps{}, status, err
			}
			m.InvalidateCache(dev)
			return model.DriveProps{}, status, err
		}
		props.DiskSeq = curSeq
		applyDVDHint(&props, udev)
	}
	entry := probeCacheEntry{props: props, diskSeq: curSeq, fromUdev: fromUdev, monitored: monitoredSeq}
	if seqMatchesCache {
		// A late udev update does not invalidate earlier negative probes for this sequence.
		entry.unreadableAttempts = cached.unreadableAttempts
		entry.rejectedUUIDs = cached.rejectedUUIDs
	}
	if props.HasMedia {
		if ctx.Err() == nil {
			m.readVolume(&entry)
		}
	} else if monitoredSeq && ctx.Err() == nil {
		// udev can publish a previous disc's identity while blkid is running.
		// Only an identity first seen after the empty probe is a late update.
		after := m.udevMedia(ctx, dev)
		entry.unreadableAttempts++
		entry.rejectedUUIDs = slices.Concat(entry.rejectedUUIDs, []string{udev.FSUUID, after.FSUUID})
	}
	return m.finishProbe(ctx, entry, gen, fromUdev || monitoredSeq || (curSeq != "" && (props.HasMedia || hasCache)), monitoredSeq)
}

// Retry failed sector reads up to the immediate limit, then after a cooldown.
func (m *LinuxManager) cachedMedia(ctx context.Context, entry probeCacheEntry, gen uint64, monitoredSeq bool) (model.DriveProps, int, error) {
	if entry.volumeFailures > 0 && (entry.volumeFailures < maxUnreadableProbeAttempts || !m.nowTime().Before(entry.volumeRetryAfter)) && ctx.Err() == nil {
		m.readVolume(&entry)
		return m.finishProbe(ctx, entry, gen, true, monitoredSeq)
	}
	return entry.detectedProps(monitoredSeq), statusDiscOK, nil
}

func (m *LinuxManager) finishProbe(ctx context.Context, entry probeCacheEntry, gen uint64, cache, monitoredSeq bool) (model.DriveProps, int, error) {
	dev := entry.props.Device
	if ctx.Err() == nil {
		if after, _ := m.diskSeq(dev); after != entry.diskSeq {
			m.InvalidateCache(dev)
			return model.DriveProps{}, statusNotReady, ErrDriveNotReady
		}
		if cache {
			m.setCachedProbeIfGen(dev, gen, entry)
		} else {
			m.InvalidateCache(dev)
		}
	}
	return entry.detectedProps(monitoredSeq), statusDiscOK, nil
}

func (m *LinuxManager) readVolume(entry *probeCacheEntry) {
	props := &entry.props
	if !props.IsDVD && (entry.fromUdev || props.IsBluRay) {
		return
	}
	var volume string
	var err error
	if m.volumeSetFn != nil {
		volume, err = m.volumeSetFn(props.Device)
	} else {
		var pvd []byte
		pvd, err = readSector16(props.Device)
		if err == nil && isISO9660PVD(pvd) {
			props.IsDVD = true
			volume = parseISO9660VolumeSet(pvd)
		}
	}
	if err != nil {
		entry.volumeFailures++
		if entry.volumeFailures >= maxUnreadableProbeAttempts {
			entry.volumeRetryAfter = m.nowTime().Add(failedProbeRetryDelay)
		}
		return
	}
	entry.volumeFailures = 0
	entry.volumeRetryAfter = time.Time{}
	props.VolumeSet = volume
}

func sameCachedMedia(a, b model.DriveProps, monitoredSeq bool) bool {
	if a.IsDVD != b.IsDVD || a.IsBluRay != b.IsBluRay || a.DiskSeq != b.DiskSeq ||
		a.FSUUID != b.FSUUID || a.FSLabel != b.FSLabel {
		return false
	}
	// Unmonitored cache hits require a usable UUID; anonymous discs need an unchanged monitored sequence.
	return UsableUUID(a.FSUUID) || (monitoredSeq && a.DiskSeq != "")
}

// propsFromMap converts udev/blkid key-value pairs into DriveProps.
func propsFromMap(dev string, info map[string]string) model.DriveProps {
	return model.DriveProps{
		Device:   dev,
		DiskSeq:  info["DISKSEQ"],
		FSUUID:   info["ID_FS_UUID"],
		FSLabel:  info["ID_FS_LABEL"],
		IsDVD:    info["ID_CDROM_MEDIA_DVD"] == "1",
		IsBluRay: info["ID_CDROM_MEDIA_BD"] == "1",
		HasMedia: info["ID_CDROM_MEDIA"] == "1",
	}
}

// parseKeyValue parses KEY=VALUE lines (used for both udevadm and blkid -o export).
func parseKeyValue(out string) map[string]string {
	res := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && k != "" {
			res[k] = v
		}
	}
	return res
}

func (m *LinuxManager) udevMedia(ctx context.Context, dev string) model.DriveProps {
	if m.udevPropsFn != nil {
		return propsFromMap(dev, m.udevPropsFn(ctx, dev))
	}
	cmd := exec.CommandContext(ctx, "udevadm", "info", "--query=property", "--name", dev)
	out, err := cmd.Output()
	if err != nil {
		return model.DriveProps{Device: dev}
	}
	return propsFromMap(dev, parseKeyValue(string(out)))
}

func applyDVDHint(props *model.DriveProps, udev model.DriveProps) {
	if !props.IsBluRay && udev.IsDVD && udev.HasMedia && UsableUUID(props.FSUUID) && props.FSUUID == udev.FSUUID &&
		(udev.DiskSeq == "" || udev.DiskSeq == props.DiskSeq) {
		props.IsDVD = true
	}
}

// A direct probe must never inherit an identity from the asynchronous udev database.
func (m *LinuxManager) directProbe(ctx context.Context, dev string) (model.DriveProps, int, error) {
	if err := ctx.Err(); err != nil {
		return model.DriveProps{}, statusNoInfo, err
	}
	statusFn := m.driveStatus
	if statusFn == nil {
		statusFn = driveStatus
	}
	status, err := statusFn(dev)
	if err != nil || status != statusDiscOK {
		return model.DriveProps{}, status, err
	}
	if err := ctx.Err(); err != nil {
		return model.DriveProps{}, status, err
	}
	blkid := m.blkidFn
	if blkid == nil {
		blkid = blkidProps
	}
	info, err := blkid(ctx, dev)
	if err != nil {
		return model.DriveProps{}, status, fmt.Errorf("blkid: %w", err)
	}
	return propsFromMap(dev, info), status, nil
}

func blkidProps(ctx context.Context, dev string) (map[string]string, error) {
	cmd := exec.CommandContext(ctx, "blkid", "-p", "-o", "export", dev)
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 2 && len(bytes.TrimSpace(exit.Stderr)) == 0 {
			return nil, nil
		}
		return nil, err
	}
	parsed := parseKeyValue(string(out))
	if len(parsed) == 0 {
		return nil, nil
	}
	info := map[string]string{
		"ID_CDROM_MEDIA": "1",
		"ID_FS_LABEL":    parsed["LABEL"],
		"ID_FS_UUID":     parsed["UUID"],
	}
	if ver := parsed["VERSION"]; ver == "2.50" || ver == "2.60" {
		info["ID_CDROM_MEDIA_BD"] = "1"
	}
	return info, nil
}

func isISO9660PVD(buf []byte) bool {
	return len(buf) >= 6 && string(buf[:6]) == "\x01CD001"
}

func readSector16(dev string) ([]byte, error) {
	f, err := os.Open(dev)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 2048)
	_, err = f.ReadAt(buf, 16*2048)
	return buf, err
}

// parseISO9660VolumeSet parses the Volume Set ID from a 2048-byte Primary Volume Descriptor.
func parseISO9660VolumeSet(pvd []byte) string {
	if len(pvd) < 318 || !isISO9660PVD(pvd) {
		return ""
	}
	return model.Clean(string(pvd[190:318]))
}

// UsableUUID rejects empty and placeholder disc identifiers.
func UsableUUID(uuid string) bool {
	return strings.Trim(strings.TrimSpace(uuid), "0-_ ") != ""
}

// RefreshAfterEvent verifies the scanned disc at operation boundaries. Only an
// unchanged monitored sequence proves continuity without an independent probe.
// A non-nil result tells callers to refresh sequence-dependent scan state.
func (m *LinuxManager) RefreshAfterEvent(ctx context.Context, dev, oldSeq, oldUUID string) (*model.DriveProps, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cur, _ := m.diskSeq(dev)
	if oldSeq != "" && cur == oldSeq && m.kernelEventPollingEnabled(dev) {
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.InvalidateCache(dev)
	if !UsableUUID(oldUUID) {
		return nil, fmt.Errorf("%w: no filesystem UUID available to verify disc identity", ErrDiscChanged)
	}
	var lastErr error
	for attempt := 0; attempt < 16; attempt++ {
		if attempt > 0 {
			if m.sleep != nil {
				m.sleep(time.Second)
			} else {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Second):
				}
			}
			cur, _ = m.diskSeq(dev)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		props, _, err := m.directProbe(ctx, dev)
		lastErr = err
		monitored := cur != "" && m.kernelEventPollingEnabled(dev)
		reusableSeq := ""
		if monitored {
			reusableSeq = cur
		}
		props.DiskSeq = cur
		// A matching sequence can still become unusable if polling drops
		// before the final check. Enrich any potential refresh before it.
		if (oldSeq != "" || monitored) && props.HasMedia && props.FSUUID == oldUUID && ctx.Err() == nil {
			if !props.IsBluRay {
				applyDVDHint(&props, m.udevMedia(ctx, dev))
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			entry := probeCacheEntry{props: props}
			m.readVolume(&entry)
			props = entry.props
		}
		after, _ := m.diskSeq(dev)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || !props.HasMedia || props.FSUUID == "" || cur != after {
			continue
		}
		if props.FSUUID != oldUUID {
			return nil, fmt.Errorf("%w: filesystem UUID changed (%s -> %s)", ErrDiscChanged, oldUUID, props.FSUUID)
		}
		if monitored && !m.kernelEventPollingEnabled(dev) {
			reusableSeq = ""
		}
		if oldSeq == reusableSeq {
			return nil, nil
		}
		props.DiskSeq = reusableSeq
		return &props, nil
	}
	if lastErr != nil {
		return nil, fmt.Errorf("%w: could not verify disc identity: %w", ErrDiscChanged, lastErr)
	}
	return nil, fmt.Errorf("%w: could not verify disc identity after drive event", ErrDiscChanged)
}

func (m *LinuxManager) Eject(ctx context.Context, dev string) error {
	if dev == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.InvalidateCache(dev)
	defer m.InvalidateCache(dev)
	if bin, err := exec.LookPath("eject"); err == nil {
		if err := exec.CommandContext(ctx, bin, dev).Run(); err == nil {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := cdromIoctl(dev, cdromEject)
	return err
}
