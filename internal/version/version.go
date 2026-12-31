// Package version exposes build-time version metadata populated via -ldflags,
// falling back to runtime/debug.ReadBuildInfo for `go install` builds.
package version

import (
	"fmt"
	"runtime/debug"
)

// Version, Commit, and Date are overridden at release time using -ldflags.
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

func init() {
	if Version != "dev" && Commit != "" {
		return
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}
	if Version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		Version = info.Main.Version
	}
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			if Commit == "" && len(s.Value) >= 7 {
				Commit = s.Value[:7]
			}
		case "vcs.time":
			if Date == "" {
				Date = s.Value
			}
		}
	}
}

// Info formats the version string along with optional commit and build date.
func Info() string {
	switch {
	case Commit != "" && Date != "":
		return fmt.Sprintf("%s (%s, %s)", Version, Commit, Date)
	case Commit != "":
		return fmt.Sprintf("%s (%s)", Version, Commit)
	default:
		return Version
	}
}
