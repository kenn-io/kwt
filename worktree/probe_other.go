//go:build !unix

package worktree

func isUnreadablePlatformError(error) bool {
	return false
}
