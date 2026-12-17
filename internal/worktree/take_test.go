package worktree

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func TestTakeSelectors(t *testing.T) {
	for _, specs := range [][]string{
		{"pkg"}, {"HEAD:pkg"}, {":/abs"}, {":a/../b"}, {":.."}, {":../outside"}, {":./x"},
		{":a\x00b"}, {":a\\b"}, {":C:/dir"}, {":.git/config"}, {":a//b"}, {":pkg", ".:pkg/a"},
		{":pkg", ".:pkg"}, {":", ".:a"},
	} {
		_, err := parseTakes(specs)
		require.Error(t, err, "%q", specs)
	}
	for _, specs := range [][]string{{":pkg", ".:pkg2"}, {":"}, {".:"}} {
		_, err := parseTakes(specs)
		require.NoError(t, err)
	}
}

func TestTakeSetup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup requires POSIX sh and executable modes")
	}
	r := NewTestRepository(t)
	write := func(file, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, file), []byte(content), 0644))
	}
	write("binary", "old\x00")
	write("run", "echo hello\n")
	write(".gitignore", "ignored\n")
	require.NoError(t, r.run("add", "binary", "run", ".gitignore"))
	require.NoError(t, r.run("commit", "-m", "fixture"))
	require.NoError(t, r.run("config", "core.filemode", "true"))
	require.NoError(t, r.run("rm", "README.md"))
	write("binary", "new\x00data")
	require.NoError(t, os.Chmod(filepath.Join(r.Path, "run"), 0755))
	require.NoError(t, os.Symlink("run", filepath.Join(r.Path, "link")))
	write("ignored", "secret")
	write("extra", "new")
	dst := filepath.Join(t.TempDir(), "dst")
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{
		Repository: "**", SetupCommands: []string{"test ! -e README.md && test -x run && test -L link && test -f extra && test ! -e ignored && cp binary observed"},
	}}})
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:"}})
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dst, "observed"))
	require.NoError(t, err)
	require.Equal(t, []byte("new\x00data"), got)
}

func TestTakeInvalid(t *testing.T) {
	r := NewTestRepository(t)
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
	dst := filepath.Join(t.TempDir(), "dst")
	opts := CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":missing"}}
	_, err := m.Create(t.Context(), opts)
	require.ErrorContains(t, err, "missing")
	opts.Takes = []string{":README.md"}
	opts.NewBranch = false
	_, err = m.Create(t.Context(), opts)
	require.ErrorContains(t, err, "--take")
	opts.NewBranch, opts.Source = true, "origin/main"
	_, err = m.Create(t.Context(), opts)
	require.ErrorContains(t, err, "--take")
	require.NoDirExists(t, dst)
	require.NoError(t, r.run("checkout", "-b", "side"))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "README.md"), []byte("side"), 0644))
	require.NoError(t, r.run("commit", "-am", "side"))
	require.NoError(t, r.run("checkout", "main"))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "README.md"), []byte("main"), 0644))
	require.NoError(t, r.run("commit", "-am", "main"))
	require.Error(t, r.run("merge", "side"))
	opts.Source = ""
	opts.Takes = []string{".:other"}
	_, err = m.Create(t.Context(), opts)
	require.ErrorContains(t, err, "unmerged")
	require.NoDirExists(t, dst)
}

func TestTakeCopyFiles(t *testing.T) {
	r := NewTestRepository(t)
	src := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
	require.NoError(t, os.Mkdir(filepath.Join(r.Path, "pkg"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "pkg", "primary"), []byte("primary"), 0644))
	require.NoError(t, os.Mkdir(filepath.Join(src, "pkg"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "pkg", "new"), []byte("linked"), 0644))
	cfg := &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"pkg/*"}}}}
	m := New(git.NewWithContext(t.Context(), src), cfg)
	dst := filepath.Join(t.TempDir(), "dst")
	opts := CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:pkg"}}
	_, err := m.Create(t.Context(), opts)
	require.ErrorContains(t, err, "copy_files")
	require.NoDirExists(t, dst)
	opts.Takes = []string{":README.md"}
	_, err = m.Create(t.Context(), opts)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dst, "pkg", "primary"))
}

func TestTakeInterrupted(t *testing.T) {
	for _, cause := range []string{"source changed", "apply failed", "cancelled"} {
		t.Run(cause, func(t *testing.T) {
			r := NewTestRepository(t)
			dst := filepath.Join(t.TempDir(), "dst")
			marker := filepath.Join(t.TempDir(), "setup")
			t.Setenv("KWT_SETUP_MARKER", marker)
			m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{
				Repository: "**", SetupCommands: []string{`echo seen > "$KWT_SETUP_MARKER"`},
			}}})
			file := filepath.Join(r.Path, "README.md")
			require.NoError(t, os.WriteFile(file, []byte("disk"), 0644))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			create := m.createGit
			m.createGit = func(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
				result, err := create(ctx, opts)
				require.NoError(t, err)
				switch cause {
				case "source changed":
					require.NoError(t, os.WriteFile(file, []byte("later"), 0644))
				case "apply failed":
					require.NoError(t, os.WriteFile(filepath.Join(dst, "README.md"), []byte("conflict"), 0644))
				case "cancelled":
					cancel()
				}
				return result, nil
			}
			_, err := m.Create(ctx, CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
			require.Error(t, err)
			require.NoFileExists(t, marker)
			require.NoDirExists(t, dst)
			require.Error(t, r.run("show-ref", "--verify", "refs/heads/take"))
		})
	}
}

func TestTakeIdentityFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell hook")
	}
	r := NewTestRepository(t)
	hooks := t.TempDir()
	require.NoError(t, r.run("config", "core.hooksPath", hooks))
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\nmkdir \"$(git rev-parse --git-dir)/kwt-generation\"\n"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "README.md"), []byte("edit"), 0644))
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{
		Repository: "**", SetupCommands: []string{"echo ran > setup"},
	}}})
	dst := filepath.Join(t.TempDir(), "dst")
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
	require.ErrorIs(t, err, shared.ErrIdentityUnavailable)
	got, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "# Test Repository\n", string(got))
	require.NoFileExists(t, filepath.Join(dst, "setup"))
}
