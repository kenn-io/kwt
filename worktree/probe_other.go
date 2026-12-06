//go:build !unix && !windows

package worktree

func isUnreadablePlatformError(error) bool {
	return false
}
