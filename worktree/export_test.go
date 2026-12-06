package worktree

import (
	"os"
	"time"
)

// BareOverrideSet exposes the per-worktree config fast path to external tests.
var BareOverrideSet = bareOverrideSet

// SetCheckoutProbeTimeoutForTest overrides a repository's per-worktree checkout
// probe bound for tests.
func SetCheckoutProbeTimeoutForTest(repo *Repository, timeout time.Duration) {
	repo.probeTimeout = timeout
}

// SetBacklinkReaderForTest overrides a repository's raw .git backlink reader
// for tests.
func SetBacklinkReaderForTest(repo *Repository, reader func(string) (string, bool, error)) {
	repo.readBacklink = reader
	repo.probeTracker = newProbeFlightTracker(maxInFlightProbes)
}

// SetStatPathForTest overrides a repository's path stat function for tests.
func SetStatPathForTest(repo *Repository, statFn func(string) (os.FileInfo, error)) {
	repo.statPath = statFn
}

// ReadBacklinkDirectForTest exposes the default direct .git backlink reader to
// tests wrapping only a selected worktree path.
func ReadBacklinkDirectForTest(path string) (string, bool, error) {
	return readWorktreeBacklinkDirect(path)
}
