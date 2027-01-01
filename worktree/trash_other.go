//go:build !unix

package worktree

func isCrossDeviceRenameError(err error) bool {
	return false
}
