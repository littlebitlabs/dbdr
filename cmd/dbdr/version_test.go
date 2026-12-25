package main

import (
	"runtime/debug"
	"testing"
)

func buildInfo(mainVersion string, settings ...string) *debug.BuildInfo {
	info := &debug.BuildInfo{Main: debug.Module{Version: mainVersion}}
	for i := 0; i+1 < len(settings); i += 2 {
		info.Settings = append(info.Settings, debug.BuildSetting{Key: settings[i], Value: settings[i+1]})
	}
	return info
}

func TestFormatVersion(t *testing.T) {
	const rev = "f88e3043652477ae9c679bdc70aeac56bf612ad8"
	for _, tc := range []struct {
		name                  string
		version, commit, date string
		info                  *debug.BuildInfo
		want                  string
	}{
		{"release build keeps its ldflags values", "v0.12.1", "f88e304", "2026-12-25T14:00:00Z",
			buildInfo("(devel)", "vcs.revision", rev, "vcs.time", "2020-01-01T00:00:00Z", "vcs.modified", "true"),
			"dbdr v0.12.1 (commit f88e304, built 2026-12-25T14:00:00Z, go1.27.5)"},
		{"go install reports the module version", "dev", "none", "unknown", buildInfo("v0.12.1"),
			"dbdr v0.12.1 (commit none, built unknown, go1.27.5)"},
		{"go build in a clean checkout", "dev", "none", "unknown",
			buildInfo("(devel)", "vcs.revision", rev, "vcs.time", "2026-12-25T14:00:00Z", "vcs.modified", "false"),
			"dbdr dev (commit f88e30436524, built 2026-12-25T14:00:00Z, go1.27.5)"},
		{"go build in a dirty checkout", "dev", "none", "unknown",
			buildInfo("(devel)", "vcs.revision", rev, "vcs.modified", "true"),
			"dbdr dev (commit f88e30436524-dirty, built unknown, go1.27.5)"},
		{"no build info", "dev", "none", "unknown", nil,
			"dbdr dev (commit none, built unknown, go1.27.5)"},
	} {
		if got := formatVersion(tc.version, tc.commit, tc.date, tc.info, "go1.27.5"); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
}
