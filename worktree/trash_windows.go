//go:build windows

package worktree

import (
	"errors"
	"syscall"
)

// winErrorNotSameDevice is Win32 ERROR_NOT_SAME_DEVICE (0x11), returned by
// MoveFileEx/os.Rename when source and destination lie on different volumes.
const winErrorNotSameDevice = syscall.Errno(17)

func isCrossDeviceRenameError(err error) bool {
	return errors.Is(err, winErrorNotSameDevice)
}
