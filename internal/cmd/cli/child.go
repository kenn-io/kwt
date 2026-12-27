package cli

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// ReportChild passes on how the command ended without a message from kwt. After
// Ctrl+C, which can also end --temp before its command starts, kwt ends itself
// by the interrupt: only then does a shell stop its loop or script.
func ReportChild(cmd *cobra.Command, err error) error {
	err = SilenceChildFailure(cmd, err)
	interrupted, ok := errors.AsType[*SignalExitError](err)
	if !ok || interrupted.Code != 128+int(syscall.SIGINT) || signal.Ignored(os.Interrupt) {
		return err
	}
	if !cmd.SilenceErrors {
		cmd.PrintErrln(cmd.ErrPrefix(), err)
		cmd.SilenceErrors = true
	}
	// Windows cannot send the interrupt, so kwt exits normally there.
	if self, findErr := os.FindProcess(os.Getpid()); findErr == nil && self.Signal(os.Interrupt) == nil {
		// The signal can arrive after Signal returns. Do not exit before it.
		time.Sleep(time.Second)
	}
	return err
}

// SilenceChildFailure leaves the command's own failure to its exit status. An
// error from kwt, alone or joined to that failure, is still printed.
func SilenceChildFailure(cmd *cobra.Command, err error) error {
	switch err := err.(type) {
	case *exec.ExitError:
		cmd.SilenceErrors = true
	case *SignalExitError:
		cmd.SilenceErrors = err.Cause != nil
	}
	return err
}
