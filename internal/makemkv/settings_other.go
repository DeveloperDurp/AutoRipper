//go:build !(darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd)

package makemkv

import "sync"

// Targets without flock only support coordination within this process.
var settingsMu sync.Mutex

func lockSettingsDir(_ string) (func(), error) {
	settingsMu.Lock()
	return settingsMu.Unlock, nil
}
