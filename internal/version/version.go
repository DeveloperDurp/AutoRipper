package version

import (
	"runtime/debug"
	"strings"
)

// Version can be overridden at link time via:
//
//	-ldflags "-X gitlab.durp.info/durfy/apps/autoripper/internal/version.Version=v0.1.1"
var Version = ""

// Current returns the running application version string.
// Priority: ldflags Version -> Go module version -> VCS short revision -> "dev".
func Current() string {
	bi, _ := debug.ReadBuildInfo()
	return resolve(Version, bi)
}

func resolve(injected string, bi *debug.BuildInfo) string {
	if v := strings.TrimSpace(injected); v != "" {
		return v
	}
	if bi != nil {
		if v := strings.TrimSpace(bi.Main.Version); v != "" && v != "(devel)" {
			return v
		}
		var rev string
		var modified bool
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = strings.TrimSpace(s.Value)
			case "vcs.modified":
				modified = strings.EqualFold(strings.TrimSpace(s.Value), "true")
			}
		}
		if rev != "" {
			if len(rev) > 8 {
				rev = rev[:8]
			}
			if modified {
				return "dev-" + rev + "-dirty"
			}
			return "dev-" + rev
		}
	}
	return "dev"
}
