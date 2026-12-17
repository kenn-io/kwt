package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kwt/internal/git"
)

func TestHandoffPatchValidation(t *testing.T) {
	repo := NewTestRepository(t)
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/handoff.git"))
	require.NoError(t, repo.run("rm", "README.md"))
	file := filepath.Join(t.TempDir(), "bundle")
	_, _, err := ExportHandoff(t.Context(), repo.Path, file)
	require.NoError(t, err)
	original, err := ReadHandoff(t.Context(), repo.Path, file)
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
			_, err := ReadHandoff(t.Context(), repo.Path, path)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "payload")
		})
	}
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, bytes.Replace(data, []byte("org/handoff"), []byte("org/handaft"), 1), 0600))
	_, err = ReadHandoff(t.Context(), repo.Path, file)
	require.ErrorContains(t, err, "checksum")
}

func TestHandoffRejectsConflictAndSubmodule(t *testing.T) {
	repo := NewTestRepository(t)
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/handoff.git"))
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
	_, _, err := ExportHandoff(t.Context(), repo.Path, path)
	require.ErrorContains(t, err, "unmerged")
	require.NoFileExists(t, path)
	require.NoError(t, repo.run("merge", "--abort"))
	require.NoError(t, repo.run("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("a", 40)+",sub"))
	_, _, err = ExportHandoff(t.Context(), repo.Path, path)
	require.Error(t, err)
	require.NoFileExists(t, path)
}

func TestHandoffHiddenIndex(t *testing.T) {
	for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
		t.Run(flag, func(t *testing.T) {
			repo := NewTestRepository(t)
			require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/handoff.git"))
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "other"), []byte("base\n"), 0600))
			require.NoError(t, repo.run("add", "other"))
			require.NoError(t, repo.run("commit", "-m", "fixture"))
			require.NoError(t, repo.run("update-index", flag, "README.md"))
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "README.md"), []byte("hidden\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path, "other"), []byte("ordinary\n"), 0600))
			file := filepath.Join(t.TempDir(), "bundle")
			_, _, err := ExportHandoff(t.Context(), repo.Path, file)
			require.ErrorContains(t, err, "README.md")
			require.NoFileExists(t, file)
		})
	}
}

func TestHandoffRejectsTransientPatch(t *testing.T) {
	repo := NewTestRepository(t)
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/handoff.git"))
	require.NoError(t, repo.run("rm", "README.md"))
	file := filepath.Join(t.TempDir(), "bundle")
	b, _, err := ExportHandoff(t.Context(), repo.Path, file)
	require.NoError(t, err)
	b.patch = append(b.patch, []byte("diff --git a/transient b/transient\nnew file mode 100644\n--- /dev/null\n+++ b/transient\n@@ -0,0 +1 @@\n+temporary\ndiff --git a/transient b/transient\ndeleted file mode 100644\n--- a/transient\n+++ /dev/null\n@@ -1 +0,0 @@\n-temporary\n")...)
	bad := filepath.Join(t.TempDir(), "bad")
	require.NoError(t, b.write(bad))
	_, err = ReadHandoff(t.Context(), repo.Path, bad)
	require.Error(t, err)
}

func TestHandoffDifferentDiffContext(t *testing.T) {
	repo := NewTestRepository(t)
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/handoff.git"))
	file := filepath.Join(repo.Path, "long")
	lines := strings.Repeat("unchanged\n", 20)
	require.NoError(t, os.WriteFile(file, []byte(lines), 0600))
	require.NoError(t, repo.run("add", "long"))
	require.NoError(t, repo.run("commit", "-m", "fixture"))
	require.NoError(t, os.WriteFile(file, []byte(strings.Repeat("unchanged\n", 10)+"changed\n"+strings.Repeat("unchanged\n", 9)), 0600))
	require.NoError(t, repo.run("config", "diff.context", "5"))
	bundle := filepath.Join(t.TempDir(), "bundle")
	_, _, err := ExportHandoff(t.Context(), repo.Path, bundle)
	require.NoError(t, err)
	require.NoError(t, repo.run("config", "--unset", "diff.context"))
	_, err = ReadHandoff(t.Context(), repo.Path, bundle)
	require.NoError(t, err)
}

func TestHandoffBinaryAndExecutable(t *testing.T) {
	repo := NewTestRepository(t)
	require.NoError(t, repo.run("remote", "add", "origin", "https://github.com/org/handoff.git"))
	binary := filepath.Join(repo.Path, "binary")
	executable := filepath.Join(repo.Path, "executable")
	require.NoError(t, os.WriteFile(binary, []byte{0, 1, 2}, 0600))
	require.NoError(t, os.WriteFile(executable, []byte("script\n"), 0644))
	require.NoError(t, repo.run("add", "binary", "executable"))
	require.NoError(t, repo.run("commit", "-m", "fixture"))
	require.NoError(t, os.WriteFile(binary, []byte{0, 3, 4}, 0600))
	require.NoError(t, os.Chmod(executable, 0755))
	bundle := filepath.Join(t.TempDir(), "bundle")
	_, _, err := ExportHandoff(t.Context(), repo.Path, bundle)
	require.NoError(t, err)
	_, err = ReadHandoff(t.Context(), repo.Path, bundle)
	require.NoError(t, err)
}

func TestHandoffOutputLimit(t *testing.T) {
	var b patchBuffer
	_, err := b.Write(make([]byte, maxHandoffPatch))
	require.NoError(t, err)
	_, err = b.Write([]byte("secret"))
	require.ErrorContains(t, err, "exceeds")
	require.NotContains(t, err.Error(), "secret")
}

func TestHandoffRecordValidation(t *testing.T) {
	for _, data := range []string{
		"1\t1\tfile\x001\t1\tfile\x00",
		"1\t1\t\x00old\x00new\x00",
	} {
		_, err := handoffNumstatPaths([]byte(data))
		require.Error(t, err)
	}
	for _, raw := range []string{
		":100644 120000 a b M\x00file\x00",
		":100644 100644 a b R100\x00old\x00new\x00",
		":100644 100644 a b M\x00../escape\x00",
		":100644 100644 a b M\x00file\x00:100644 100644 a b M\x00file\x00",
	} {
		_, err := handoffRawPaths([]byte(raw))
		require.Error(t, err)
	}
}

func TestHandoffCommandErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, handoffCommandError(ctx, errors.New("secret"), "git failed"), context.Canceled)
	require.ErrorIs(t, handoffCommandError(t.Context(), errHandoffLimit, "git failed"), errHandoffLimit)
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
