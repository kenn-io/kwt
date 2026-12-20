package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
)

func newHandoffRepository(t *testing.T) *TestRepository {
	t.Helper()
	repo := NewTestRepository(t)
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/handoff.git"))
	return repo
}

func TestHandoffPatchValidation(t *testing.T) {
	repo := newHandoffRepository(t)
	require.NoError(t, repo.run("rm", "README.md"))
	file := filepath.Join(t.TempDir(), "bundle")
	_, _, err := ExportHandoff(t.Context(), repo.Path, file, &models.Config{})
	require.NoError(t, err)
	original, err := ReadHandoff(t.Context(), repo.Path, file, &models.Config{})
	require.NoError(t, err)
	for _, tc := range []struct{ name, patch string }{
		{"escape", "diff --git a/../leak b/../leak\nnew file mode 100644\n--- /dev/null\n+++ b/../leak\n@@ -0,0 +1 @@\n+payload\n"},
		{"link", "diff --git a/link b/link\nnew file mode 120000\n--- /dev/null\n+++ b/link\n@@ -0,0 +1 @@\n+../outside\n"},
		{"gitlink", "diff --git a/sub b/sub\nnew file mode 160000\n--- /dev/null\n+++ b/sub\n@@ -0,0 +1 @@\n+Subproject commit " + original.Base + "\n"},
		{"base", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := *original
			if tc.patch == "" {
				b.Base = strings.Repeat("a", len(b.Base))
			} else {
				b.patch = []byte(tc.patch)
			}
			path := filepath.Join(t.TempDir(), "bad")
			require.NoError(t, b.write(path))
			_, err := ReadHandoff(t.Context(), repo.Path, path, &models.Config{})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "payload")
		})
	}
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, bytes.Replace(data, []byte("org/handoff"), []byte("org/handaft"), 1), 0600))
	_, err = ReadHandoff(t.Context(), repo.Path, file, &models.Config{})
	require.ErrorContains(t, err, "checksum")
}

func TestHandoffRejectsConflictAndSubmodule(t *testing.T) {
	repo := newHandoffRepository(t)
	path := filepath.Join(t.TempDir(), "patch")
	require.NoError(t, repo.run("branch", "other"))
	change := func(body string) {
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte(body), 0600))
		require.NoError(t, repo.run("commit", "-am", body))
	}
	change("one")
	require.NoError(t, repo.run("checkout", "other"))
	change("two")
	require.Error(t, repo.run("merge", "main"))
	_, _, err := ExportHandoff(t.Context(), repo.Path, path, &models.Config{})
	require.ErrorContains(t, err, "unmerged")
	require.NoFileExists(t, path)
	require.NoError(t, repo.run("merge", "--abort"))
	require.NoError(t, repo.run("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("a", 40)+",sub"))
	_, _, err = ExportHandoff(t.Context(), repo.Path, path, &models.Config{})
	require.Error(t, err)
	require.NoFileExists(t, path)
}

func TestHandoffHiddenIndex(t *testing.T) {
	for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
		t.Run(flag, func(t *testing.T) {
			repo := newHandoffRepository(t)
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "other"), []byte("base\n"), 0600))
			require.NoError(t, repo.run("add", "other"))
			require.NoError(t, repo.run("commit", "-m", "fixture"))
			require.NoError(t, repo.run("update-index", flag, "README.md"))
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("hidden\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "other"), []byte("ordinary\n"), 0600))
			file := filepath.Join(t.TempDir(), "bundle")
			_, _, err := ExportHandoff(t.Context(), repo.Path, file, &models.Config{})
			require.ErrorContains(t, err, "README.md")
			require.ErrorContains(t, err, "sparse checkout")
			require.NoFileExists(t, file)
		})
	}
}

func TestHandoffDifferentDiffContext(t *testing.T) {
	t.Setenv("GIT_DIFF_OPTS", "--unified=0")
	repo := newHandoffRepository(t)
	lines := strings.Repeat("unchanged\n", 20)
	for _, name := range []string{"long", "other"} {
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path, name), []byte(lines), 0600))
	}
	require.NoError(t, repo.run("add", "long", "other"))
	require.NoError(t, repo.run("commit", "-m", "fixture"))
	for _, name := range []string{"long", "other"} {
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path, name), []byte(strings.Repeat("unchanged\n", 10)+"changed\n"+strings.Repeat("unchanged\n", 9)), 0600))
	}
	for _, context := range []string{"0", "5"} {
		t.Run(context, func(t *testing.T) {
			require.NoError(t, repo.run("config", "diff.context", context))
			bundle := filepath.Join(t.TempDir(), "bundle")
			b, _, err := ExportHandoff(t.Context(), repo.Path, bundle, &models.Config{})
			require.NoError(t, err)
			require.Contains(t, string(b.patch), "@@ -8,7 +8,7 @@")
			require.NoError(t, repo.run("config", "--unset", "diff.context"))
			_, err = ReadHandoff(t.Context(), repo.Path, bundle, &models.Config{})
			require.NoError(t, err)
		})
	}
}

func TestHandoffBinaryAndExecutable(t *testing.T) {
	repo := newHandoffRepository(t)
	binary := filepath.Join(repo.Path, "binary")
	executable := filepath.Join(repo.Path, "executable")
	require.NoError(t, os.WriteFile(binary, []byte{0, 1, 2}, 0600))
	require.NoError(t, os.WriteFile(executable, []byte("script\n"), 0644))
	require.NoError(t, repo.run("add", "binary", "executable"))
	require.NoError(t, repo.run("commit", "-m", "fixture"))
	require.NoError(t, os.WriteFile(binary, []byte{0, 3, 4}, 0600))
	require.NoError(t, os.Chmod(executable, 0755))
	bundle := filepath.Join(t.TempDir(), "bundle")
	_, _, err := ExportHandoff(t.Context(), repo.Path, bundle, &models.Config{})
	require.NoError(t, err)
	b, err := ReadHandoff(t.Context(), repo.Path, bundle, &models.Config{})
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "restored")
	require.NoError(t, repo.run("worktree", "add", "-b", "restored", dst))
	require.NoError(t, b.Apply(t.Context(), git.NewOffline(t.Context(), dst, nil), dst, "restored"))
	data, err := os.ReadFile(filepath.Join(dst, "binary"))
	require.NoError(t, err)
	require.Equal(t, []byte{0, 3, 4}, data)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dst, "executable"))
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&0111)
	}
}

func TestHandoffRecordValidation(t *testing.T) {
	for _, raw := range []string{
		":100644 120000 a b M\x00file\x00",
		":100644 100644 a b R100\x00old\x00new\x00",
		":100644 100644 a b M\x00../escape\x00",
	} {
		_, err := checkHandoffPaths([]byte(raw))
		require.Error(t, err)
	}
}

func TestHandoffCommandErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, handoffCommandError(ctx, errors.New("secret"), "git failed"), context.Canceled)
	require.ErrorIs(t, handoffCommandError(t.Context(), git.ErrStdoutLimitExceeded, "git failed"), errHandoffLimit)
	err := handoffCommandError(t.Context(), errors.New("secret"), "git failed")
	require.EqualError(t, err, "git failed")
}

func TestHandoffOutputBeyondOneMiB(t *testing.T) {
	repo := NewTestRepository(t)
	contents := bytes.Repeat([]byte("x"), (1<<20)+1)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "large"), contents, 0600))
	require.NoError(t, repo.run("add", "large"))
	require.NoError(t, repo.run("commit", "-m", "large fixture"))
	g := git.NewOffline(t.Context(), repo.Path, nil)
	got, err := handoffOutput(t.Context(), g, nil, nil, "show", "HEAD:large")
	require.NoError(t, err)
	require.Equal(t, contents, got)
}

func TestHandoffProjectIdentityComparison(t *testing.T) {
	for _, tc := range []struct {
		remote, project string
		valid           bool
	}{
		{"https://github.com/Org/Repo.git", "github.com/org/repo", true},
		{"ssh://git@example.com/team/my%20repo.git", "example.com/team/my repo", true},
		{"ssh://git@example.com/team/my%20repo.git", "example.com/team/my repo\t", false},
		{"ssh://git@example.com/team/my%20repo.git", "example.com/team/my\trepo", false},
		{"https://example.com/Org/Repo.git", "example.com/org/repo", false},
		{"https://github.com/Org/Repo.git", " github.com/Org/Repo\n", false},
	} {
		t.Run(tc.project, func(t *testing.T) {
			repo := NewTestRepository(t)
			require.NoError(t, repo.run("remote", "add", "origin", tc.remote))
			require.NoError(t, repo.run("rm", "README.md"))
			file := filepath.Join(t.TempDir(), "bundle")
			b, _, err := ExportHandoff(t.Context(), repo.Path, file, &models.Config{})
			require.NoError(t, err)
			b.Project = tc.project
			file = filepath.Join(t.TempDir(), "modified")
			require.NoError(t, b.write(file))
			_, err = ReadHandoff(t.Context(), repo.Path, file, &models.Config{})
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestHandoffVersionDiagnostic(t *testing.T) {
	repo := newHandoffRepository(t)
	require.NoError(t, repo.run("rm", "README.md"))
	b, _, err := ExportHandoff(t.Context(), repo.Path, filepath.Join(t.TempDir(), "bundle"), &models.Config{})
	require.NoError(t, err)
	b.Version = 2
	file := filepath.Join(t.TempDir(), "new")
	require.NoError(t, b.write(file))
	_, err = ReadHandoff(t.Context(), repo.Path, file, &models.Config{})
	require.ErrorContains(t, err, "unsupported handoff version")
}

func TestHandoffPatchThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture requires privileges")
	}
	repo := NewTestRepository(t)
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(repo.Path, "link")))
	require.NoError(t, repo.run("add", "link"))
	require.NoError(t, repo.run("commit", "-m", "symlink fixture"))
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/repo.git"))
	require.NoError(t, repo.run("rm", "README.md"))
	b, _, err := ExportHandoff(t.Context(), repo.Path, filepath.Join(t.TempDir(), "bundle"), &models.Config{})
	require.NoError(t, err)
	b.patch = []byte("diff --git a/link/escaped b/link/escaped\nnew file mode 100644\n--- /dev/null\n+++ b/link/escaped\n@@ -0,0 +1 @@\n+payload\n")
	file := filepath.Join(t.TempDir(), "patch")
	require.NoError(t, b.write(file))
	_, err = ReadHandoff(t.Context(), repo.Path, file, &models.Config{})
	require.Error(t, err)
	require.NoFileExists(t, filepath.Join(outside, "escaped"))
}

func TestHandoffSplitIndex(t *testing.T) {
	repo := newHandoffRepository(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "private-name"), []byte("contents"), 0600))
	require.NoError(t, repo.run("add", "private-name"))
	require.NoError(t, repo.run("config", "core.splitIndex", "true"))
	file := filepath.Join(t.TempDir(), "bundle")
	_, _, err := ExportHandoff(t.Context(), repo.Path, file, &models.Config{})
	require.NoError(t, err)
	_, err = ReadHandoff(t.Context(), repo.Path, file, &models.Config{})
	require.NoError(t, err)
	files, err := filepath.Glob(filepath.Join(repo.Path, ".git", "sharedindex.*"))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestHandoffRejectsLFS(t *testing.T) {
	for _, attr := range []string{"base", "result", "disk"} {
		t.Run(attr, func(t *testing.T) {
			repo := newHandoffRepository(t)
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte("README.md filter=lfs diff=lfs merge=lfs -text\n"), 0600))
			if attr != "disk" {
				require.NoError(t, repo.run("add", ".gitattributes"))
			}
			if attr == "base" {
				require.NoError(t, repo.run("commit", "-m", "lfs attributes"))
				require.NoError(t, repo.run("rm", ".gitattributes"))
			}
			pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 100\n"
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte(pointer), 0600))
			file := filepath.Join(t.TempDir(), "bundle")
			_, _, err := ExportHandoff(t.Context(), repo.Path, file, &models.Config{})
			require.ErrorContains(t, err, "LFS")
			require.NotContains(t, err.Error(), "oid sha256:")
			require.NoFileExists(t, file)
		})
	}
}

func TestHandoffRejectsUnsupportedWrites(t *testing.T) {
	repo := newHandoffRepository(t)
	require.NoError(t, repo.run("rm", "README.md"))
	b, _, err := ExportHandoff(t.Context(), repo.Path, filepath.Join(t.TempDir(), "original"), &models.Config{})
	require.NoError(t, err)
	deletion := string(b.patch)
	add := func(name, body string) string {
		return "diff --git a/" + name + " b/" + name + "\nnew file mode 100644\n--- /dev/null\n+++ b/" + name + "\n@@ -0,0 +1 @@\n+" + body + "\n"
	}
	for name, patch := range map[string]string{
		"file to directory": deletion + add("README.md/file", "added"),
		"case rename":       deletion + add("readme.md", "added"),
		"case collision":    add("Config", "one") + add("config", "two"),
		"base collision":    add("readme.md", "added"),
		"lfs":               add(".gitattributes", "*.bin filter=lfs") + add("new.bin", "pointer"),
	} {
		t.Run(name, func(t *testing.T) {
			b.patch = []byte(patch)
			file := filepath.Join(t.TempDir(), "bundle")
			require.NoError(t, b.write(file))
			_, err := ReadHandoff(t.Context(), repo.Path, file, &models.Config{})
			require.Error(t, err)
		})
	}
}
