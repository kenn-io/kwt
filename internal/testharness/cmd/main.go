// Command testharness runs the repository's Go tests inside the test isolation
// boundary.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"go.kenn.io/kwt/internal/testharness"
)

func main() {
	// Ctrl-C reaches the whole process group. Cancel the tests instead of
	// exiting, so the harness still stops detached tmux servers and removes
	// its scratch state.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	exitCode := testharness.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(exitCode)
}
