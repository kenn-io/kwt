package worktree

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	shared "go.kenn.io/kwt/worktree"
)

func ensureTestGeneration(t *testing.T, repo, checkout string) string {
	t.Helper()
	generation, err := openSharedWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), checkout, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	return generation
}

func openedRecord(t *testing.T, path string) *registry.WorktreeEntry {
	t.Helper()
	reg, err := registry.New()
	require.NoError(t, err)
	entry, ok := reg.Get(path)
	require.True(t, ok)
	return entry
}

func TestRecordOpenedExactBranch(t *testing.T) {
	for _, tc := range []struct {
		name, branch string
		redirect     bool
	}{
		{"tag collision", "feature/tagged", false},
		{"non-breaking space", "feature/ending\u00a0", false},
		{"ambient bindings", "feature/bound", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, other := NewTestRepository(t).Path, NewTestRepository(t).Path
			path := filepath.Join(t.TempDir(), "checkout")
			gitOutput(t, repo, "worktree", "add", "-b", tc.branch, path)
			gitOutput(t, repo, "tag", tc.branch)
			generation := ensureTestGeneration(t, repo, path)
			if tc.redirect {
				t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
				t.Setenv("GIT_WORK_TREE", other)
			}
			require.NoError(t, RecordOpened(t.Context(), path, generation))
			require.Equal(t, tc.branch, openedRecord(t, path).Branch)
		})
	}
}

func TestRecordOpenedRefreshesReview(t *testing.T) {
	repo := NewTestRepository(t).Path
	gitOutput(t, repo, "remote", "add", "origin", "https://github.com/acme/widget.git")
	path := filepath.Join(t.TempDir(), "checkout")
	gitOutput(t, repo, "worktree", "add", "-b", "feature", path)
	generation := ensureTestGeneration(t, repo, path)
	require.NoError(t, RecordOpened(t.Context(), path, generation))
	entry := openedRecord(t, path)
	require.Equal(t, "github.com/acme/widget", entry.Repository)
	entry.Hash = "preserved"
	entry.UnreviewedRemoteSource = true
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(entry))
	gitOutput(t, path, "switch", "-c", "another")
	require.NoError(t, RecordOpened(t.Context(), path, generation))
	entry = openedRecord(t, path)
	require.Equal(t, "another", entry.Branch)
	require.Equal(t, "preserved", entry.Hash)
	require.False(t, entry.UnreviewedRemoteSource)
}

func TestRecordOpenedLeavesUnchangedRegistryBytes(t *testing.T) {
	repo := NewTestRepository(t).Path
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	generation := ensureTestGeneration(t, repo, repo)
	branch, err := git.ExactBranch(t.Context(), repo)
	require.NoError(t, err)
	entry, err := json.Marshal(map[string]any{"path": repo, "branch": branch, "generation": generation, "future": map[string]any{"v": 3}})
	require.NoError(t, err)
	raw := append(append([]byte("[  "), entry...), []byte("  ]\n")...)
	filename := filepath.Join(home, "registry.json")
	require.NoError(t, os.WriteFile(filename, raw, 0600))
	require.NoError(t, RecordOpened(t.Context(), repo, generation))
	got, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.Equal(t, raw, got)
}

func TestRecordOpenedReportsFailures(t *testing.T) {
	repo := NewTestRepository(t).Path

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, RecordOpened(canceled, repo, "generation"), context.Canceled)

	home := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(home, "registry.json"), 0700))
	t.Setenv("KWT_HOME", home)
	require.ErrorContains(t, RecordOpened(t.Context(), repo, "generation"), "review could not be recorded")

	if runtime.GOOS == "windows" {
		return // The Git wrapper is a POSIX shell script.
	}
	t.Setenv("KWT_HOME", t.TempDir())
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	wrapper := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(wrapper, "git"), []byte(
		"#!/bin/sh\nif [ \"$1\" = symbolic-ref ]; then exit 128; fi\nexec \"$KWT_REAL_GIT\" \"$@\"\n",
	), 0700)) //nolint:gosec // The wrapper must be executable.
	t.Setenv("KWT_REAL_GIT", realGit)
	t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.Error(t, RecordOpened(t.Context(), repo, "generation"), "a failed branch lookup is not a detached HEAD")
}
