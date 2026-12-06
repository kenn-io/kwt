//go:build windows

package worktree

import (
	"errors"

	"golang.org/x/sys/windows"
)

func isUnreadablePlatformError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_NOT_READY) ||
		errors.Is(err, windows.ERROR_IO_DEVICE) ||
		errors.Is(err, windows.ERROR_DEV_NOT_EXIST) ||
		errors.Is(err, windows.ERROR_BAD_NETPATH) ||
		errors.Is(err, windows.ERROR_BAD_NET_NAME) ||
		errors.Is(err, windows.ERROR_UNEXP_NET_ERR) ||
		errors.Is(err, windows.ERROR_NETWORK_UNREACHABLE) ||
		errors.Is(err, windows.ERROR_HOST_UNREACHABLE) ||
		errors.Is(err, windows.ERROR_SEM_TIMEOUT)
}
