package worktree

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
