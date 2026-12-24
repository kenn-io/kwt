package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func TestDiffSubprocess(t *testing.T) {
	binary, cleanup := buildDaemonTestBinaries(t)
	primary, linked := cmdtest.NewWidgetWorktrees(t)
	home := cmdtest.NewWidgetHome(t, primary)
	registerDaemonCleanup(t, cleanup, home)
	out, meta, err := runInventoryCommand(t, binary, home, linked, "diff", "", "--from", "HEAD")
	require.Error(t, err, "stdout=%s stderr=%s", out, meta)
	assert.Contains(t, string(meta), "worktree path must not be empty")
	base := strings.TrimSpace(cmdtest.GitOutput(t, linked, "rev-parse", "HEAD"))
	write := func(name, data string) {
		t.Helper()
		file := filepath.Join(linked, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(data), 0o644))
	}
	write("internal/api/committed", "one\n")
	write("internal/api/live", "initial\n")
	write("internal/api/undo", "temporary\n")
	write("internal/api2/other", "other\n")
	cmdtest.Git(t, linked, "add", ".")
	cmdtest.Git(t, linked, "commit", "-m", "feature")
	require.NoError(t, os.Remove(filepath.Join(linked, "internal/api/undo")))
	write("internal/api/live", "staged\n")
	write("internal/api/data", "\x00binary")
	cmdtest.Git(t, linked, "add", "internal/api/live", "internal/api/data")
	write("internal/api/live", "unstaged\n")
	write("internal/api/my notes", "untracked\n")
	cmdtest.Git(t, linked, "config", "diff.external", "must-never-run")
	diff := func(mode string) ([]byte, []byte, error) {
		return runInventoryCommand(t, binary, home, linked, "diff", linked, "--from", "HEAD~1", "--path", "internal/api", mode)
	}
	out, meta, err = diff("--stat")
	require.NoError(t, err, "stdout=%s stderr=%s", out, meta)
	assert.Contains(t, string(out), "Base: "+base)
	assert.Contains(t, string(out), "Omitted paths: 1")
	assert.Contains(t, string(out), `Untracked: "internal/api/my notes"`)
	assert.Contains(t, string(out), "3 files changed")
	assert.Contains(t, string(out), "\n\n internal/api/")
	assert.NotContains(t, string(out), "diff --git")
	out, meta, err = diff("--patch")
	require.NoError(t, err, "stderr=%s", meta)
	assert.True(t, strings.HasPrefix(string(out), "diff --git "))
	assert.Contains(t, string(out), "+one")
	assert.Contains(t, string(out), "+unstaged")
	assert.Contains(t, string(out), "GIT binary patch")
	for _, excluded := range []string{"undo", "api2", "my notes", "+staged", "Base:"} {
		assert.NotContains(t, string(out), excluded)
	}
	assert.Contains(t, string(meta), "Base: "+base)
	assert.Contains(t, string(meta), "Omitted paths: 1")
	write("internal/api/live", strings.Repeat("x", 1<<20))
	out, _, err = diff("--patch")
	require.Error(t, err)
	assert.Empty(t, out)
}
