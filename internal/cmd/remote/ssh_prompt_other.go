//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package remote

import (
	"errors"
	"os"
)

func newTerminalPasswordReader(*os.File) (terminalPasswordReader, error) {
	return nil, errors.New("interruptible terminal password input is unsupported on this platform")
}
