//go:build unix

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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

func TestExecTempInterruptCheckout(t *testing.T) {
	repo := newTUITestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("README.md filter=blocking\n"), 0600))
	runTUITestGit(t, repo, "add", ".gitattributes")
	runTUITestGit(t, repo, "commit", "-m", "add filter attribute")
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	script := filepath.Join(dir, "filter")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho $$ > '"+ready+"'\nexec sleep 30\n"), 0700))
	runTUITestGit(t, repo, "config", "filter.blocking.smudge", script)
	c := tempExecCommand(t, repo, "--", "true")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	require.NoError(t, c.Start())
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	t.Cleanup(func() {
		_ = c.Process.Kill()
		if data, err := os.ReadFile(ready); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, c.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-done:
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 143, exit.ExitCode(), stderr.String())
		list := runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain")
		require.Contains(t, list, "locked initializing")
		_, tail, ok := strings.Cut(stderr.String(), "left temporary checkout: ")
		require.True(t, ok, stderr.String())
		path, _, ok := strings.Cut(tail, ": ")
		require.True(t, ok, stderr.String())
		require.Contains(t, list, "worktree "+filepath.ToSlash(path)+"\n")
	case <-time.After(3 * time.Second):
		t.Fatal("checkout did not respond to SIGTERM")
	}
}

func TestExecTempForegroundInterruptOnce(t *testing.T) {
	if ready := os.Getenv("KWT_TEST_TEMP_INTERRUPT_READY"); ready != "" {
		signals := make(chan os.Signal, 4)
		signal.Notify(signals, syscall.SIGINT)
		require.NoError(t, os.WriteFile(ready, nil, 0600))
		select {
		case <-signals:
		case <-time.After(10 * time.Second):
			os.Exit(2)
		}
		select {
		case <-signals:
			os.Exit(3)
		case <-time.After(500 * time.Millisecond):
			os.Exit(0)
		}
	}
	repo := newTUITestRepo(t)
	ready := filepath.Join(t.TempDir(), "ready")
	c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempForegroundInterruptOnce$")
	c.Env = append(c.Env, "KWT_TEST_TEMP_INTERRUPT_READY="+ready)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	require.NoError(t, c.Start())
	t.Cleanup(func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) })
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, syscall.Kill(-c.Process.Pid, syscall.SIGINT))
	require.NoError(t, <-done, stderr.String())
}
