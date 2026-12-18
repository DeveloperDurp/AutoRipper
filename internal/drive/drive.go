package drive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gitlab.durp.info/durfy/apps/autoripper/internal/model"
)

const (
	// Linux CDROM ioctl constants (<linux/cdrom.h>).
	cdromEject       = 0x5309
	cdromDriveStatus = 0x5326

	StatusNoInfo       = 0
	StatusNoDisc       = 1
	StatusTrayOpen     = 2
	StatusNotReady     = 3
	StatusDiscOK       = 4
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
	DriveStatus(dev string) (int, error)
	DiskSeq(dev string) (string, error)
	CheckBusy(dev string) error
	RefreshAfterEvent(ctx context.Context, dev, oldSeq, oldUUID string) (*model.DriveProps, error)
	Eject(ctx context.Context, dev string) error
}

// LinuxManager implements Manager using /dev/sr*, udevadm, blkid, sysfs, and ioctl.
type LinuxManager struct {
	Sleep       func(time.Duration)
	globDevs    func() ([]string, error)
	driveStatus func(string) (int, error)
	udevPropsFn func(context.Context, string) map[string]string
	blkidFn     func(context.Context, string, map[string]string) map[string]string
}

func NewLinuxManager() *LinuxManager {
	return &LinuxManager{Sleep: time.Sleep}
}

func (m *LinuxManager) DriveStatus(dev string) (int, error) {
	f, err := os.OpenFile(dev, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return StatusNoInfo, err
	}
	defer f.Close()
	r1, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), cdromDriveStatus, 0)
	if errno != 0 {
		return StatusNoInfo, errno
	}
	return int(r1), nil
}

func (m *LinuxManager) DiskSeq(dev string) (string, error) {
	b, err := os.ReadFile(filepath.Join(sysBlockDir(dev), "diskseq"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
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

func (m *LinuxManager) CheckBusy(dev string) error {
	// Check if any makemkvcon process currently has an open .mkv file descriptor.
	entries, _ := filepath.Glob("/proc/[0-9]*")
	for _, proc := range entries {
		comm, err := os.ReadFile(filepath.Join(proc, "comm"))
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(comm)), "makemkvcon") {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(proc, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(proc, "fd", fd.Name()))
			if err == nil && strings.HasSuffix(strings.ToLower(target), ".mkv") {
				return fmt.Errorf("%w: MakeMKV is currently writing %s", ErrDriveBusy, filepath.Base(target))
			}
		}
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
		glob := m.globDevs
		if glob == nil {
			glob = func() ([]string, error) { return filepath.Glob("/dev/sr[0-9]*") }
		}
		matches, _ := glob()
		sort.Strings(matches)
		devs = matches
	}

	var found []model.DriveProps
	var openTrays []string
	var notReady []string
	var unreadable []string
	for _, dev := range devs {
		if err := ctx.Err(); err != nil {
			return model.DriveProps{}, err
		}
		props, status, statusErr := m.probeDevice(ctx, dev)
		if props.HasMedia {
			found = append(found, props)
			continue
		}
		if statusErr == nil {
			switch status {
			case StatusTrayOpen:
				openTrays = append(openTrays, dev)
			case StatusNotReady:
				notReady = append(notReady, dev)
			case StatusDiscOK:
				unreadable = append(unreadable, dev)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return model.DriveProps{}, err
	}
	if len(found) == 0 {
		if requested != "" {
			if len(openTrays) > 0 {
				return model.DriveProps{}, fmt.Errorf("%w (%s)", ErrTrayOpen, requested)
			}
			if len(notReady) > 0 {
				return model.DriveProps{}, fmt.Errorf("%w (%s)", ErrDriveNotReady, requested)
			}
			if len(unreadable) > 0 {
				return model.DriveProps{}, fmt.Errorf("%w (%s)", ErrDiscUnreadable, requested)
			}
			return model.DriveProps{}, fmt.Errorf("%w in %s", ErrNoDisc, requested)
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
	udevFn := m.udevPropsFn
	if udevFn == nil {
		udevFn = udevProps
	}
	info := udevFn(ctx, dev)
	status := StatusNoInfo
	var statusErr error
	if info["ID_CDROM_MEDIA"] != "1" {
		statusFn := m.driveStatus
		if statusFn == nil {
			statusFn = m.DriveStatus
		}
		status, statusErr = statusFn(dev)
		if statusErr == nil && status == StatusDiscOK {
			blkid := m.blkidFn
			if blkid == nil {
				blkid = mergeBlkid
			}
			info = blkid(ctx, dev, info)
		}
	}
	props := PropsFromMap(dev, info)
	if props.DiskSeq == "" {
		if seq, err := m.DiskSeq(dev); err == nil {
			props.DiskSeq = seq
		}
	}
	if props.HasMedia && props.IsDVD {
		if vs, err := ReadISO9660VolumeSet(dev); err == nil && vs != "" {
			props.VolumeSet = vs
		}
	}
	return props, status, statusErr
}

// PropsFromMap converts udev/blkid key-value pairs into DriveProps.
func PropsFromMap(dev string, info map[string]string) model.DriveProps {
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

// ParseKeyValue parses KEY=VALUE lines (used for both udevadm and blkid -o export).
func ParseKeyValue(out string) map[string]string {
	res := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && k != "" {
			res[k] = v
		}
	}
	return res
}

func udevProps(ctx context.Context, dev string) map[string]string {
	cmd := exec.CommandContext(ctx, "udevadm", "info", "--query=property", "--name", dev)
	out, err := cmd.Output()
	if err != nil {
		return map[string]string{}
	}
	return ParseKeyValue(string(out))
}

func mergeBlkid(ctx context.Context, dev string, info map[string]string) map[string]string {
	cmd := exec.CommandContext(ctx, "blkid", "-p", "-o", "export", dev)
	out, err := cmd.Output()
	if err != nil {
		return info
	}
	parsed := ParseKeyValue(string(out))
	if len(parsed) == 0 {
		return info
	}
	merged := make(map[string]string, len(info)+5)
	for k, v := range info {
		merged[k] = v
	}
	merged["ID_CDROM_MEDIA"] = "1"
	if parsed["LABEL"] != "" && merged["ID_FS_LABEL"] == "" {
		merged["ID_FS_LABEL"] = parsed["LABEL"]
	}
	if parsed["UUID"] != "" && merged["ID_FS_UUID"] == "" {
		merged["ID_FS_UUID"] = parsed["UUID"]
	}
	ver := parsed["VERSION"]
	if ver == "2.50" || ver == "2.60" {
		merged["ID_CDROM_MEDIA_BD"] = "1"
	} else if merged["ID_CDROM_MEDIA_DVD"] != "1" {
		if ok, _ := hasISO9660PVD(dev); ok {
			merged["ID_CDROM_MEDIA_DVD"] = "1"
		}
	}
	return merged
}

func hasISO9660PVD(dev string) (bool, error) {
	f, err := os.Open(dev)
	if err != nil {
		return false, err
	}
	defer f.Close()
	buf := make([]byte, 2048)
	n, err := f.ReadAt(buf, 16*2048)
	if err != nil || n < 6 {
		return false, err
	}
	return string(buf[:6]) == "\x01CD001", nil
}

// ReadISO9660VolumeSet extracts the 128-byte Volume Set Identifier from sector 16.
// Many TV DVDs embed season/disc tags here (e.g. "S5_D2_R0") even when the UDF label omits them.
func ReadISO9660VolumeSet(dev string) (string, error) {
	f, err := os.Open(dev)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, 2048)
	if _, err := f.ReadAt(buf, 16*2048); err != nil {
		return "", err
	}
	return ParseISO9660VolumeSet(buf), nil
}

// ParseISO9660VolumeSet parses the Volume Set ID from a 2048-byte Primary Volume Descriptor.
func ParseISO9660VolumeSet(pvd []byte) string {
	if len(pvd) < 318 || string(pvd[:6]) != "\x01CD001" {
		return ""
	}
	return strings.Trim(model.Clean(string(pvd[190:318])), " \x00")
}

// RefreshAfterEvent returns nil if DISKSEQ is unchanged. If DISKSEQ changed, it waits
// for the drive to settle and verifies the same filesystem UUID is still inserted.
func (m *LinuxManager) RefreshAfterEvent(ctx context.Context, dev, oldSeq, oldUUID string) (*model.DriveProps, error) {
	if oldSeq == "" {
		return nil, nil
	}
	if cur, err := m.DiskSeq(dev); err == nil && cur == oldSeq {
		return nil, nil
	}
	if oldUUID == "" {
		return nil, fmt.Errorf("%w: no filesystem UUID available to verify disc identity", ErrDiscChanged)
	}
	sleep := m.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for attempt := 0; attempt < 16; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				sleep(time.Second)
			}
		}
		props, err := m.Detect(ctx, dev)
		if err != nil {
			continue
		}
		cur, err := m.DiskSeq(dev)
		if err != nil || cur == "" || props.DiskSeq != cur || props.FSUUID == "" {
			continue
		}
		if props.FSUUID != oldUUID {
			return nil, fmt.Errorf("%w: filesystem UUID changed (%s -> %s)", ErrDiscChanged, oldUUID, props.FSUUID)
		}
		return &props, nil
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
	if bin, err := exec.LookPath("eject"); err == nil {
		if err := exec.CommandContext(ctx, bin, dev).Run(); err == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.OpenFile(dev, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), cdromEject, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
