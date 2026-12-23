package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTmuxRunEnv also keeps kwt's own server in the test's socket directory.
// kwt clears TMUX_TMPDIR for that server, so a tmux wrapper sets it again.
func newTmuxRunEnv(t *testing.T) sessionEnv {
	t.Helper()
	env := newSessionEnv(t)
	realTmux, err := exec.LookPath("tmux")
	require.NoError(t, err)
	bin := t.TempDir()
	wrapper := fmt.Sprintf(
		"#!/bin/sh\nTMUX_TMPDIR='%s' exec '%s' \"$@\"\n", env.tmpdir, realTmux,
	)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte(wrapper), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return env
}

func (e sessionEnv) listTmuxRuns(t *testing.T) []tmuxSessionRecord {
	t.Helper()
	output, err := e.kwt(t, "", nil, "tmux", "list", "--json")
	require.NoError(t, err, output)
	var records []tmuxSessionRecord
	require.NoError(t, json.Unmarshal([]byte(output), &records), output)
	return records
}

// runToCompletion runs command in dir with kwt tmux run and returns once it
// has ended, whether or not its session survives.
func (e sessionEnv) runToCompletion(t *testing.T, dir, command string) {
	t.Helper()
	e.mustTmux(t, "-L", "kwt", "new-session", "-d", "-s", "keeper", "sleep 600")
	for _, hook := range []string{"pane-died", "pane-exited"} {
		e.mustTmux(t, "-L", "kwt", "set-hook", "-g", hook, "wait-for -S command-ended")
	}
	output, err := e.kwt(t, "", []string{"HOME=" + t.TempDir()}, "tmux", "run", "-w", dir, command)
	require.NoError(t, err, output)
	e.mustTmux(t, "-L", "kwt", "wait-for", "command-ended")
}

func TestTmuxRunDetachesUnlessNoDetachIsSet(t *testing.T) {
	env := newTmuxRunEnv(t)

	// Attaching fails because the child process has no terminal.
	output, err := env.kwt(t, "", nil, "tmux", "run", "--id", "background", "sleep 600")
	require.NoError(t, err, output)
	_, err = env.kwt(t, "", nil, "tmux", "run", "--id", "attached", "--no-detach", "sleep 600")
	require.Error(t, err)

	assert.Len(t, env.listTmuxRuns(t), 2)
}

func TestTmuxRunKeepsSessionAfterCommandEnds(t *testing.T) {
	env := newTmuxRunEnv(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	env.runToCompletion(t, dir, "echo tests-failed; exit 3")

	runs := env.listTmuxRuns(t)
	require.Len(t, runs, 1)
	assert.Equal(t, dir, runs[0].WorkingDir)
	assert.Contains(t, env.mustTmux(t, "-L", "kwt", "capture-pane", "-p", "-S", "-", "-t", runs[0].SessionName), "tests-failed")
	assert.Equal(t, "3", env.mustTmux(
		t, "-L", "kwt", "list-panes", "-t", runs[0].SessionName, "-F", "#{pane_dead_status}",
	))
}

func TestTmuxRunUsesFolderNameLiterally(t *testing.T) {
	for _, name := range []string{"C#", "Team #Sales"} {
		t.Run(name, func(t *testing.T) {
			env := newTmuxRunEnv(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			dir := filepath.Join(root, name)
			require.NoError(t, os.Mkdir(dir, 0755))

			env.runToCompletion(t, dir, "touch made-here")

			assert.FileExists(t, filepath.Join(dir, "made-here"))
			runs := env.listTmuxRuns(t)
			require.Len(t, runs, 1)
			assert.Equal(t, dir, runs[0].WorkingDir)
		})
	}
}

func TestTmuxKillFindsSessionByRunIdentifier(t *testing.T) {
	const identifier = "v1.2:web app/C#$"
	env := newTmuxRunEnv(t)
	for _, id := range []string{identifier, identifier + "-next"} {
		output, err := env.kwt(t, "", nil, "tmux", "run", "--id", id, "sleep 600")
		require.NoError(t, err, output)
	}

	output, err := env.kwt(t, "", nil, "tmux", "kill", "--yes", identifier)

	require.NoError(t, err, output)
	runs := env.listTmuxRuns(t)
	require.Len(t, runs, 1)
	assert.Contains(t, runs[0].Identifier, "next")
}
