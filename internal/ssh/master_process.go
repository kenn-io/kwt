package ssh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

const (
	masterKillTimeout  = 2 * time.Second
	masterScanInterval = 25 * time.Millisecond
)

// killMasters ends every OpenSSH master with a control socket in directory and
// returns once none is left. The caller must own directory: its random name in
// a master's command line is what proves that the master is the caller's.
func killMasters(ctx context.Context, directory string) error {
	ticker := time.NewTicker(masterScanInterval)
	defer ticker.Stop()
	for {
		processes, err := process.ProcessesWithContext(ctx)
		if err != nil {
			return fmt.Errorf("list SSH masters: %w", err)
		}
		remaining := false
		for _, candidate := range processes {
			// Take the handle before reading the arguments. Where the system
			// supports it, the signal then cannot reach a later process that
			// reuses the PID.
			handle, err := os.FindProcess(int(candidate.Pid))
			if err != nil {
				continue
			}
			arguments, err := candidate.CmdlineSliceWithContext(ctx)
			if err == nil && isMasterIn(directory, arguments) {
				remaining = true
				if err := handle.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					_ = handle.Release()
					return fmt.Errorf("stop SSH master %d: %w", candidate.Pid, err)
				}
			}
			_ = handle.Release()
		}
		if !remaining {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for SSH masters to end: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// isMasterIn tells a master from the clients that share its socket: only the
// master runs with -MNf.
func isMasterIn(directory string, arguments []string) bool {
	if !slices.Contains(arguments, "-MNf") {
		return false
	}
	socket := slices.Index(arguments, "-S") + 1
	return socket > 0 && socket < len(arguments) &&
		filepath.Dir(strings.ReplaceAll(arguments[socket], "%%", "%")) == directory
}
