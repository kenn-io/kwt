//go:build !windows

package testharness

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// go test's test binaries outlive a killed go test. Canceling must end every
// process the command started before the harness removes the tmux wrapper,
// or a surviving test would start servers in the account's socket directory.
func TestExecuteCommandEndsDescendantsWhenCanceled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := executeCommand(ctx, os.Environ(), io.Discard, io.Discard,
			"/bin/sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "sh", pidFile)
		done <- err
	}()

	var descendant int
	deadline := time.Now().Add(10 * time.Second)
	for descendant == 0 {
		if time.Now().After(deadline) {
			t.Fatal("descendant process did not start")
		}
		if data, err := os.ReadFile(pidFile); err == nil && strings.HasSuffix(string(data), "\n") {
			descendant, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("executeCommand did not return after cancellation")
	}

	if processExists(descendant) {
		if process, err := os.FindProcess(descendant); err == nil {
			_ = process.Kill()
		}
		t.Fatalf("descendant %d still runs after executeCommand returned", descendant)
	}
}
