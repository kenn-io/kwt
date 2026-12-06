//go:build unix

package worktree

import (
	"errors"
	"syscall"
)

func isUnreadablePlatformError(err error) bool {
	return errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.ESTALE) ||
		errors.Is(err, syscall.ETIMEDOUT)
}
