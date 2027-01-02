//go:build unix

package worktree

import (
	"errors"
	"syscall"
)

func isCrossDeviceRenameError(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
