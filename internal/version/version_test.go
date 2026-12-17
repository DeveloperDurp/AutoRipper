package version

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	cases := []struct {
		name     string
		injected string
		bi       *debug.BuildInfo
		want     string
	}{
		{
			name:     "ldflags version takes precedence",
			injected: " v0.1.2 ",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.1.0"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "a17f04f268618e45dd1a5cfe1bd2d830a3113c1c"},
				},
			},
			want: "v0.1.2",
		},
		{
			name: "module version used when not devel",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.1.0"},
			},
			want: "v0.1.0",
		},
		{
			name: "vcs revision fallback when devel",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "a17f04f268618e45dd1a5cfe1bd2d830a3113c1c"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "dev-a17f04f2",
		},
		{
			name: "vcs revision with dirty flag",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "a17f04f268618e45dd1a5cfe1bd2d830a3113c1c"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "dev-a17f04f2-dirty",
		},
		{
			name: "short vcs revision preserved",
			bi: &debug.BuildInfo{
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abc123"},
				},
			},
			want: "dev-abc123",
		},
		{
			name: "fallback to dev when no build info",
			bi:   nil,
			want: "dev",
		},
		{
			name: "fallback to dev when devel without vcs",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
			},
			want: "dev",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolve(tc.injected, tc.bi); got != tc.want {
				t.Fatalf("resolve(%q, %+v) = %q, want %q", tc.injected, tc.bi, got, tc.want)
			}
		})
	}
}
