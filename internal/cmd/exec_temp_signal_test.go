//go:build unix

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExecTempSignal(t *testing.T) {
	if ready := os.Getenv("KWT_TEST_TEMP_READY"); ready != "" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
		require.NoError(t, os.WriteFile(ready, nil, 0600))
		select {
		case sig := <-signals:
			fmt.Print(sig)
			os.Exit(0)
		case <-time.After(10 * time.Second):
			t.Fatal("signal was not forwarded")
		}
	}
	repo := newTUITestRepo(t)
	before := runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain")
	ready := filepath.Join(t.TempDir(), "ready")
	c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempSignal$")
	c.Env = append(c.Env, "KWT_TEST_TEMP_READY="+ready)
	var out, stderr bytes.Buffer
	c.Stdout, c.Stderr = &out, &stderr
	require.NoError(t, c.Start())
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("child exited before signal: %v: %s", err, stderr.String())
		case <-ticker.C:
			if _, err := os.Stat(ready); err == nil {
				require.NoError(t, c.Process.Signal(syscall.SIGTERM))
				err = <-done
				require.NoError(t, err, stderr.String())
				require.Equal(t, syscall.SIGTERM.String(), out.String())
				require.Equal(t, before, runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain"))
				return
			}
		}
	}
}
