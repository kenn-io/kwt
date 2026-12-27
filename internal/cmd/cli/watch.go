package cli

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/kwt/internal/utils"
)

// SetupWatchMode initializes cursor control and cancellation handling
func SetupWatchMode(parent context.Context) (func(), context.Context) {
	hideCursor := "\033[?25l"
	showCursor := "\033[?25h"

	fmt.Print(hideCursor)

	ctx, cancel := context.WithCancel(parent)

	cleanup := func() {
		fmt.Print(showCursor)
		cancel()
	}

	return cleanup, ctx
}

// RunWatchLoop runs the main watch loop with periodic refreshes
func RunWatchLoop(ctx context.Context, refresh func() error, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Initial refresh
	if err := refresh(); err != nil {
		return err
	}

	// Main loop
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := refresh(); err != nil {
				fmt.Printf("Error: %s\n", utils.PrintableText(err.Error()))
			}
		}
	}
}
