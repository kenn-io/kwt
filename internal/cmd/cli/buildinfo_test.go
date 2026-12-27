package cli

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCurrentBuildInfoSeparatesSourceRevisionTimeFromBuildDate(t *testing.T) {
	oldVersion, oldCommit, oldDate, oldRevisionTime := Version, Commit, Date, RevisionTime
	oldReadBuildInfo := ReadBuildInfo
	t.Cleanup(func() {
		Version, Commit, Date, RevisionTime = oldVersion, oldCommit, oldDate, oldRevisionTime
		ReadBuildInfo = oldReadBuildInfo
	})
	Version = "sha-build"
	Commit = "explicit-revision"
	Date = "2026-08-09T13:00:00Z"
	RevisionTime = "2026-08-09T12:00:00Z"
	ReadBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "embedded-revision"},
			{Key: "vcs.time", Value: "2026-08-09T11:00:00Z"},
		}}, true
	}

	info := CurrentBuildInfo()
	assert.Equal(t, "explicit-revision", info.Revision)
	assert.Equal(t, "2026-08-09T12:00:00Z", info.RevisionTime)
	assert.Equal(t, "2026-08-09T13:00:00Z", info.Date)
}

func TestCurrentBuildInfoUsesVCSTimeForUnstampedRevisionTime(t *testing.T) {
	oldVersion, oldCommit, oldDate, oldRevisionTime := Version, Commit, Date, RevisionTime
	oldReadBuildInfo := ReadBuildInfo
	t.Cleanup(func() {
		Version, Commit, Date, RevisionTime = oldVersion, oldCommit, oldDate, oldRevisionTime
		ReadBuildInfo = oldReadBuildInfo
	})
	Version, Commit, Date, RevisionTime = "dev", "none", "unknown", ""
	ReadBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{
			Main: debug.Module{Version: "v1.2.3"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "embedded-revision"},
				{Key: "vcs.time", Value: "2026-08-09T12:00:00Z"},
			},
		}, true
	}

	info := CurrentBuildInfo()
	assert.Equal(t, "embedded-revision", info.Revision)
	assert.Equal(t, "2026-08-09T12:00:00Z", info.RevisionTime)
	assert.Equal(t, "2026-08-09T12:00:00Z", info.Date)
}

func TestCurrentBuildInfoRejectsVCSTimeForMismatchedExplicitRevision(t *testing.T) {
	oldVersion, oldCommit, oldDate, oldRevisionTime := Version, Commit, Date, RevisionTime
	oldReadBuildInfo := ReadBuildInfo
	t.Cleanup(func() {
		Version, Commit, Date, RevisionTime = oldVersion, oldCommit, oldDate, oldRevisionTime
		ReadBuildInfo = oldReadBuildInfo
	})
	Version, Commit, Date, RevisionTime = "sha-build", "explicit-revision", "unknown", ""
	ReadBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "ambient-revision"},
			{Key: "vcs.time", Value: "2026-08-09T12:00:00Z"},
		}}, true
	}

	info := CurrentBuildInfo()
	assert.Equal(t, "explicit-revision", info.Revision)
	assert.Empty(t, info.RevisionTime)
	assert.Equal(t, "2026-08-09T12:00:00Z", info.Date)
}

func TestCurrentBuildInfoRejectsOrderingIdentityForModifiedSource(t *testing.T) {
	oldVersion, oldCommit, oldDate, oldRevisionTime := Version, Commit, Date, RevisionTime
	oldReadBuildInfo := ReadBuildInfo
	t.Cleanup(func() {
		Version, Commit, Date, RevisionTime = oldVersion, oldCommit, oldDate, oldRevisionTime
		ReadBuildInfo = oldReadBuildInfo
	})
	Version = "sha-build"
	Commit = "0123456789abcdef0123456789abcdef01234567"
	Date = "unknown"
	RevisionTime = "2026-08-09T12:00:00Z"
	ReadBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: Commit},
			{Key: "vcs.time", Value: RevisionTime},
			{Key: "vcs.modified", Value: "true"},
		}}, true
	}

	info := CurrentBuildInfo()
	assert.Equal(t, Commit+"-dirty", info.Revision)
	assert.Empty(t, info.RevisionTime)
	assert.Equal(t, "2026-08-09T12:00:00Z", info.Date)
}
