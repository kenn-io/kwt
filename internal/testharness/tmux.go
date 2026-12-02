package testharness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// privateTmux gives the test run its own tmux socket directory. kwt runs named
// servers with TMUX_TMPDIR unset on purpose, so a test that exercises that rule
// would otherwise put its socket in the account's /tmp/tmux-<uid>, beside the
// developer's real kwt server. A tmux wrapper first on PATH restores the
// private directory whenever kwt clears TMUX_TMPDIR.
type privateTmux struct {
	root      string
	socketDir string
	binDir    string
	tmux      string
}

// startPrivateTmux returns nil when tmux is not on the environment's PATH, so
// tests that need tmux still skip.
func startPrivateTmux(environment []string) (*privateTmux, error) {
	if runtime.GOOS == "windows" {
		return nil, nil
	}
	tmux := lookPath(environmentLookup(environment, "PATH"), "tmux")
	if tmux == "" {
		return nil, nil
	}
	// A tmux socket path must fit in sun_path (104 bytes on macOS). macOS's
	// per-user TMPDIR is too long for kwt's test socket names.
	root, err := os.MkdirTemp("/tmp", "kwt-tmux-")
	if err != nil {
		return nil, fmt.Errorf("create private tmux directory: %w", err)
	}
	tmuxState := &privateTmux{
		root:      root,
		socketDir: filepath.Join(root, "sockets"),
		binDir:    filepath.Join(root, "bin"),
		tmux:      tmux,
	}
	if err = tmuxState.prepare(); err != nil {
		return nil, errors.Join(err, os.RemoveAll(root))
	}
	return tmuxState, nil
}

func (p *privateTmux) prepare() error {
	if err := os.Chmod(p.root, 0o700); err != nil {
		return fmt.Errorf("protect private tmux directory: %w", err)
	}
	for _, dir := range []string{p.socketDir, p.binDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	wrapper := fmt.Sprintf(
		"#!/bin/sh\nif [ -z \"${TMUX_TMPDIR:-}\" ]; then\n\tTMUX_TMPDIR=%s\n\texport TMUX_TMPDIR\nfi\nexec %s \"$@\"\n",
		shellQuote(p.socketDir),
		shellQuote(p.tmux),
	)
	if err := os.WriteFile(filepath.Join(p.binDir, "tmux"), []byte(wrapper), 0o700); err != nil {
		return fmt.Errorf("write tmux wrapper: %w", err)
	}
	return nil
}

// environment points tmux at the private directory. It also drops TMUX and
// TMUX_PANE, which would otherwise send a bare tmux command to the caller's
// server.
func (p *privateTmux) environment(environment []string) []string {
	if p == nil {
		return environment
	}
	path := environmentLookup(environment, "PATH")
	result := withoutEnvironment(environment, func(key string) bool {
		upper := strings.ToUpper(key)
		return upper == "PATH" || upper == "TMUX" || upper == "TMUX_PANE" || upper == "TMUX_TMPDIR"
	})
	if path != "" {
		path = string(os.PathListSeparator) + path
	}
	return append(result, "PATH="+p.binDir+path, "TMUX_TMPDIR="+p.socketDir)
}

// stop ends servers that tests left running, whose sockets are about to be
// removed, and deletes the directory.
func (p *privateTmux) stop() error {
	if p == nil {
		return nil
	}
	sockets, _ := filepath.Glob(filepath.Join(p.socketDir, "tmux-*", "*"))
	for _, socket := range sockets {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		// A socket whose server already exited makes kill-server fail; the
		// directory removal below cleans it up.
		_ = exec.CommandContext(ctx, p.tmux, "-S", socket, "kill-server").Run()
		cancel()
	}
	if err := os.RemoveAll(p.root); err != nil {
		return fmt.Errorf("remove private tmux directory: %w", err)
	}
	return nil
}

func environmentLookup(environment []string, name string) string {
	value := ""
	for _, entry := range environment {
		key, entryValue, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, name) {
			value = entryValue
		}
	}
	return value
}

// lookPath finds an executable on an explicit PATH. exec.LookPath reads only
// the process PATH, but the harness resolves tmux for the test environment.
// The result is absolute: the wrapper runs from each test's package
// directory, and a relative "." result would find the wrapper itself.
func lookPath(path, name string) string {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		candidate, err := filepath.Abs(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate
		}
	}
	return ""
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
