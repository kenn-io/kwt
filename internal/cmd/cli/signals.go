package cli

import (
	"context"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"

	"github.com/spf13/cobra"
)

type SignalExitError struct {
	Code  int
	Cause error
}

func (e *SignalExitError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "command interrupted"
}

func (e *SignalExitError) Unwrap() error { return e.Cause }

func (e *SignalExitError) ExitCode() int { return e.Code }

func WithGracefulSignals(
	run func(*cobra.Command, []string) error,
) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		parent := cmd.Context()
		ctx, cancel := context.WithCancel(parent)
		cmd.SetContext(ctx)

		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		done := make(chan struct{})
		handlerDone := make(chan struct{})
		var signalExitCode atomic.Int32
		go func() {
			defer close(handlerDone)
			select {
			case received := <-signals:
				switch received {
				case os.Interrupt:
					signalExitCode.Store(130)
				case syscall.SIGTERM:
					signalExitCode.Store(143)
				}
				signal.Stop(signals)
				cancel()
			case <-done:
			}
		}()

		err := run(cmd, args)
		signal.Stop(signals)
		close(done)
		<-handlerDone
		cancel()
		cmd.SetContext(parent)
		if code := signalExitCode.Load(); code != 0 {
			return &SignalExitError{Code: int(code), Cause: err}
		}
		return err
	}
}
