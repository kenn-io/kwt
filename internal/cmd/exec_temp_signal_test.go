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
	"go.kenn.io/kwt/internal/cmd/cmdtest"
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
	repo := cmdtest.NewRepo(t)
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
				return
			}
		}
	}
}

func TestExecTempInterruptCheckout(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	before := cmdtest.GitOutput(t, repo, "worktree", "list", "--porcelain")
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	script := "#!/bin/sh\ncase \" $* \" in *\" reset --hard HEAD \"*) echo $$ > '" + ready + "'; exec sleep 30;; esac\nexec '" + realGit + "' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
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
	err = <-done
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 143, exit.ExitCode(), stderr.String())
	require.NotContains(t, stderr.String(), "left temporary checkout: ")
	require.Equal(t, before, cmdtest.GitOutput(t, repo, "worktree", "list", "--porcelain"))
}

func TestExecTempForegroundInterruptOnce(t *testing.T) {
	if ready := os.Getenv("KWT_TEST_TEMP_INTERRUPT_READY"); ready != "" {
		interrupts := make(chan os.Signal, 4)
		terms := make(chan os.Signal, 1)
		signal.Notify(interrupts, syscall.SIGINT)
		signal.Notify(terms, syscall.SIGTERM)
		require.NoError(t, os.WriteFile(ready, nil, 0600))
		<-interrupts
		require.NoError(t, os.WriteFile(ready+".received", nil, 0600))
		<-terms // kwt has processed the forwarded SIGTERM before the child exits.
		select {
		case <-interrupts:
			os.Exit(3)
		default:
			os.Exit(0)
		}
	}
	repo := cmdtest.NewRepo(t)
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
	require.Eventually(t, func() bool { _, err := os.Stat(ready + ".received"); return err == nil }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, c.Process.Signal(syscall.SIGTERM))
	require.NoError(t, <-done, stderr.String())
}

func TestExecTempCheckoutCredentialIsolation(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	marker := filepath.Join(dir, "env")
	script := "#!/bin/sh\ncase \" $* \" in *\" reset --hard HEAD \"*) printf '%s|%s|%s|%s' \"$KWT_GITHUB_TOKEN\" \"$kwt_fleet_token\" \"$CuStOm_FlEeT\" \"$ORDINARY_FIXTURE\" > '" + marker + "';; esac\nexec '" + realGit + "' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[fleet]\ntoken_env = 'CUSTOM_FLEET'\n"), 0600))
	c := tempExecCommand(t, repo, "--", "true")
	c.Env = append(c.Env, "KWT_HOME="+home, "KWT_GITHUB_TOKEN=synthetic-github", "kwt_fleet_token=synthetic-fleet", "CuStOm_FlEeT=synthetic-custom", "ORDINARY_FIXTURE=preserved")
	out, err := c.CombinedOutput()
	require.NoError(t, err, "%s", out)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "|||preserved", string(data))
}
