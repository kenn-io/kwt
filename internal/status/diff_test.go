package status

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitpkg "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

func TestDiffDiscardsPatchOnGenerationChange(t *testing.T) {
	primary, path, _, generation := newInspectionTestWorktrees(t)
	require.NoError(t, os.WriteFile(filepath.Join(path, "tracked.txt"), []byte("changed"), 0o644))
	inventory := &inspectionTestInventory{query: func(context.Context, lifecycle.Request) (lifecycle.Result, error) {
		return lifecycle.Result{Snapshot: lifecycle.Snapshot{Config: &models.Config{}, Entries: []lifecycle.Entry{{
			Path: path, Generation: generation, Repository: lifecycle.Repository{FullPath: "local/test-repository"},
		}}}}, nil
	}}
	s := NewInspectionService(InspectionServiceOptions{Inventory: inventory})
	read := s.readGeneration
	reads := 0
	s.readGeneration = func(ctx context.Context, root string, protected []string) (string, error) {
		reads++
		if reads == 2 {
			runStatusTestGit(t, primary, "worktree", "remove", "--force", path)
			runStatusTestGit(t, primary, "worktree", "add", path, "feature")
			_, err := openSharedWorktrees(t, gitpkg.NewWithContext(ctx, primary)).EnsureIdentity(ctx, path, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
			require.NoError(t, err)
		}
		return read(ctx, root, protected)
	}
	got, err := s.Diff(t.Context(), path, "HEAD", nil, true)
	var typed *service.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, service.RegistrationChanged, typed.Code)
	assert.Equal(t, 2, reads)
	assert.Empty(t, got)
}

func TestDiffOutputIgnoresDisplayConfig(t *testing.T) {
	path, _, _, _ := newInspectionTestWorktrees(t)
	name := strings.Repeat("long-name-", 10) + "file.txt"
	original := "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"
	require.NoError(t, os.WriteFile(filepath.Join(path, name), []byte(original), 0o644))
	runStatusTestGit(t, path, "add", name)
	runStatusTestGit(t, path, "commit", "-m", "add file")
	baseCmd := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD^")
	baseCmd.Dir = path
	base, err := baseCmd.Output()
	require.NoError(t, err)
	runStatusTestGit(t, path, "update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(string(base))+",outside-submodule")
	runStatusTestGit(t, path, "commit", "-m", "add gitlink")
	headCmd := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
	headCmd.Dir = path
	head, err := headCmd.Output()
	require.NoError(t, err)
	runStatusTestGit(t, path, "update-index", "--cacheinfo", "160000,"+strings.TrimSpace(string(head))+",outside-submodule")
	runStatusTestGit(t, path, "config", "diff.noprefix", "true")
	runStatusTestGit(t, path, "config", "diff.context", "0")
	t.Setenv("GIT_DIFF_OPTS", "--unified=0")
	runStatusTestGit(t, path, "config", "diff.ignoreSubmodules", "all")
	require.NoError(t, os.WriteFile(filepath.Join(path, name), []byte(strings.Replace(original, "four", "changed", 1)), 0o644))
	stat, err := collectDiff(t.Context(), path, nil, "HEAD", []string{name}, false)
	require.NoError(t, err)
	assert.Equal(t, []string{name}, stat.Tracked)
	assert.Equal(t, 1, stat.Omitted)
	assert.Contains(t, string(stat.Output), name)
	assert.NotContains(t, string(stat.Output), "diff --git")
	patch, err := collectDiff(t.Context(), path, nil, "HEAD", []string{name}, true)
	require.NoError(t, err)
	assert.Contains(t, string(patch.Output), "--- a/"+name)
	assert.Contains(t, string(patch.Output), "+++ b/"+name)
	assert.Contains(t, string(patch.Output), " one\n two\n three\n-four\n+changed\n five\n six\n seven\n")
	runStatusTestGit(t, path, "checkout", "HEAD", "--", name)
	apply := exec.CommandContext(t.Context(), "git", "apply", "-")
	apply.Dir, apply.Stdin = path, bytes.NewReader(patch.Output)
	out, err := apply.CombinedOutput()
	require.NoError(t, err, "%s", out)
	content, err := os.ReadFile(filepath.Join(path, name))
	require.NoError(t, err)
	assert.Contains(t, string(content), "changed")
}

func TestDiffSubmodulePatchIgnoresConfig(t *testing.T) {
	for _, format := range []string{"log", "diff"} {
		t.Run(format, func(t *testing.T) {
			path, _, _, _ := newInspectionTestWorktrees(t)
			source := t.TempDir()
			runStatusTestGit(t, source, "init", "-b", "main")
			runStatusTestGit(t, source, "config", "user.name", "Test User")
			runStatusTestGit(t, source, "config", "user.email", "test@example.com")
			require.NoError(t, os.WriteFile(filepath.Join(source, "file.txt"), []byte("before\n"), 0o644))
			runStatusTestGit(t, source, "add", "file.txt")
			runStatusTestGit(t, source, "commit", "-m", "initial")
			runStatusTestGit(t, path, "-c", "protocol.file.allow=always", "submodule", "add", source, "sub")
			runStatusTestGit(t, path, "commit", "-m", "add submodule")
			sub := filepath.Join(path, "sub")
			runStatusTestGit(t, sub, "config", "user.name", "Test User")
			runStatusTestGit(t, sub, "config", "user.email", "test@example.com")
			require.NoError(t, os.WriteFile(filepath.Join(sub, "file.txt"), []byte("after\n"), 0o644))
			runStatusTestGit(t, sub, "add", "file.txt")
			runStatusTestGit(t, sub, "commit", "-m", "change submodule")
			oidCmd := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
			oidCmd.Dir = sub
			oid, err := oidCmd.Output()
			require.NoError(t, err)
			runStatusTestGit(t, path, "config", "diff.submodule", format)
			got, err := collectDiff(t.Context(), path, nil, "HEAD", []string{"sub"}, true)
			require.NoError(t, err)
			assert.Equal(t, []string{"sub"}, got.Tracked)
			assert.Contains(t, string(got.Output), "+Subproject commit "+strings.TrimSpace(string(oid)))
			apply := exec.CommandContext(t.Context(), "git", "apply", "--cached", "-")
			apply.Dir, apply.Stdin = path, bytes.NewReader(got.Output)
			out, err := apply.CombinedOutput()
			require.NoError(t, err, "%s", out)
			index := exec.CommandContext(t.Context(), "git", "rev-parse", ":sub")
			index.Dir = path
			indexed, err := index.Output()
			require.NoError(t, err)
			assert.Equal(t, string(oid), string(indexed))
		})
	}
}

func TestDiffRenameAcrossBoundary(t *testing.T) {
	path, _, _, _ := newInspectionTestWorktrees(t)
	require.NoError(t, os.Mkdir(filepath.Join(path, "selected"), 0o755))
	require.NoError(t, os.Rename(filepath.Join(path, "tracked.txt"), filepath.Join(path, "selected", "moved.txt")))
	runStatusTestGit(t, path, "add", "-A")
	got, err := collectDiff(t.Context(), path, nil, "HEAD", []string{"selected"}, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"selected/moved.txt"}, got.Tracked)
	assert.Equal(t, 1, got.Omitted)
}

func TestDiffLiteralPathsAndOmissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("newline in a filename")
	}
	path, _, _, _ := newInspectionTestWorktrees(t)
	runStatusTestGit(t, path, "rm", "--cached", "tracked.txt")
	for _, name := range []string{"[ab]", "a", "line\nbreak"} {
		require.NoError(t, os.WriteFile(filepath.Join(path, name), []byte("new"), 0o644))
	}
	runStatusTestGit(t, path, "--literal-pathspecs", "add", "[ab]", "a")
	got, err := collectDiff(t.Context(), path, nil, "HEAD", []string{"[ab]"}, true)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Omitted)
	assert.Contains(t, string(got.Output), "b/[ab]")
	assert.NotContains(t, string(got.Output), "b/a")
	got, err = collectDiff(t.Context(), path, nil, "HEAD", []string{"tracked.txt", "line\nbreak"}, false)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Omitted)
	assert.Equal(t, []string{"tracked.txt"}, got.Tracked)
	assert.Equal(t, []string{"line\nbreak", "tracked.txt"}, got.Untracked)
}

func TestDiffRejectsUnsafeInputs(t *testing.T) {
	s := &inspectionService{}
	for _, p := range []string{"", ".", "/outside", "sub/../other", "sub//dir"} {
		_, err := s.Diff(t.Context(), t.TempDir(), "HEAD", []string{p}, false)
		var typed *service.Error
		require.ErrorAs(t, err, &typed)
		assert.Equal(t, service.InvalidRequest, typed.Code, p)
	}
	for _, from := range []string{"", "--help", "^HEAD"} {
		_, err := s.Diff(t.Context(), t.TempDir(), from, nil, false)
		var typed *service.Error
		require.ErrorAs(t, err, &typed)
		assert.Equal(t, service.InvalidRequest, typed.Code, from)
	}
}
