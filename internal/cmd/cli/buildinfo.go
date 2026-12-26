// Package cli holds what kwt's command packages share: configuration checks,
// build identity, signals, worktree selection, completion, and JSON errors.
package cli

import (
	"fmt"
	"runtime/debug"
)

// The root command copies the values stamped by the linker into these.
var (
	Version      = "dev"
	Commit       = "none"
	Date         = "unknown"
	RevisionTime = ""
)

var ReadBuildInfo = debug.ReadBuildInfo

type BuildInfo struct {
	Version      string
	Revision     string
	RevisionTime string
	Date         string
	Display      string
}

func CurrentBuildInfo() BuildInfo {
	buildVersion, buildRevision := Version, Commit
	buildRevisionTime, buildDate := RevisionTime, Date
	info, ok := ReadBuildInfo()
	if ok {
		var vcsRevision, vcsTime string
		var vcsModified bool
		if buildVersion == "dev" &&
			info.Main.Version != "" && info.Main.Version != "(devel)" {
			buildVersion = info.Main.Version
		}
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				vcsRevision = setting.Value
			case "vcs.time":
				vcsTime = setting.Value
				if buildDate == "unknown" && setting.Value != "" {
					buildDate = setting.Value
				}
			case "vcs.modified":
				vcsModified = setting.Value == "true"
			}
		}
		if buildRevision == "none" && vcsRevision != "" {
			buildRevision = vcsRevision
		}
		if buildRevisionTime == "" && vcsTime != "" &&
			vcsRevision != "" && buildRevision == vcsRevision {
			buildRevisionTime = vcsTime
		}
		if vcsModified {
			if buildRevision == "" || buildRevision == "none" {
				buildRevision = "dirty"
			} else {
				buildRevision += "-dirty"
			}
			buildRevisionTime = ""
		}
	}
	displayRevision := buildRevision
	if len(displayRevision) > 7 {
		displayRevision = displayRevision[:7]
	}
	return BuildInfo{
		Version:      buildVersion,
		Revision:     buildRevision,
		RevisionTime: buildRevisionTime,
		Date:         buildDate,
		Display: fmt.Sprintf(
			"%s (commit: %s, built: %s)",
			buildVersion,
			displayRevision,
			buildDate,
		),
	}
}

// VersionString returns a formatted version string using build info.
func VersionString() string { return CurrentBuildInfo().Display }
