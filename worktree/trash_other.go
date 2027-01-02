//go:build !unix && !windows

package worktree

func isCrossDeviceRenameError(err error) bool {
	return false
}
