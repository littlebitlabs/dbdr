package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// version, commit, and date are injected at build time via -ldflags
// (see scripts/build.sh). Without them (`go install`, a plain `go
// build`, `go run`) they stay at these defaults, and versionString
// falls back to what the Go toolchain recorded in the binary.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func versionString() string {
	info, _ := debug.ReadBuildInfo()
	return formatVersion(version, commit, date, info, runtime.Version())
}

// buildVersion is the version alone, as dump files record it.
func buildVersion() string {
	info, _ := debug.ReadBuildInfo()
	if version == "dev" && info != nil && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}

// formatVersion builds the --version line. A value set with -ldflags is
// used as it is. A value still at its default is taken from info, if the
// toolchain recorded one: the module version (`go install ...@vX.Y.Z`),
// and the VCS revision, commit time and whether the tree had uncommitted
// changes (a build inside a checkout).
func formatVersion(version, commit, date string, info *debug.BuildInfo, goVersion string) string {
	if info != nil {
		if version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			version = info.Main.Version
		}
		var revision, time string
		dirty := false
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				revision = s.Value
			case "vcs.time":
				time = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if commit == "none" && revision != "" {
			if len(revision) > 12 {
				revision = revision[:12]
			}
			commit = revision
			if dirty {
				commit += "-dirty"
			}
		}
		if date == "unknown" && time != "" {
			date = time
		}
	}
	return fmt.Sprintf("dbdr %s (commit %s, built %s, %s)", version, commit, date, goVersion)
}
