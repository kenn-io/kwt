package worktree

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func TestTakeSelectors(t *testing.T) {
	for _, specs := range [][]string{
		{"pkg"}, {"HEAD:pkg"}, {":/abs"}, {":a/../b"}, {":.."}, {":../outside"}, {":./x"},
		{":a\x00b"}, {":a\\b"}, {":a//b"}, {":pkg", ".:pkg/a"},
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
	t.Run("partial staging", func(t *testing.T) {
		r := NewTestRepository(t)
		file := filepath.Join(r.Path, "README.md")
		require.NoError(t, os.WriteFile(file, []byte("staged"), 0644))
		require.NoError(t, r.run("add", "README.md"))
		require.NoError(t, os.WriteFile(file, []byte("disk"), 0644))
		index, err := os.ReadFile(filepath.Join(r.Path, ".git", "index"))
		require.NoError(t, err)
		dst := filepath.Join(t.TempDir(), "dst")
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
		_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":README.md"}})
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dst, "README.md"))
		require.NoError(t, err)
		require.Equal(t, "staged", string(got))
		after, err := os.ReadFile(filepath.Join(r.Path, ".git", "index"))
		require.NoError(t, err)
		require.Equal(t, index, after)
	})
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

func TestTakeInterrupted(t *testing.T) {
	for _, cause := range []string{"apply failed", "cancelled"} {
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

func TestTakePrivateObjects(t *testing.T) {
	r := NewTestRepository(t)
	g := git.NewWithContext(t.Context(), r.Path)
	before, err := g.RunWithContext(t.Context(), "count-objects")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "new"), []byte("unique new content"), 0644))
	_, err = captureTakes(t.Context(), r.Path, t.TempDir(), []take{{path: "new", disk: true}}, nil, "", nil)
	require.NoError(t, err)
	after, err := g.RunWithContext(t.Context(), "count-objects")
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestTakeCopyMatchesFrozen(t *testing.T) {
	r := NewTestRepository(t)
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "new.env"), []byte("late"), 0644))
	dst := t.TempDir()
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"*.env"}}}})
	m.runPostWorktreeSetupWithCopies(t.Context(), "branch", dst, nil)
	require.NoFileExists(t, filepath.Join(dst, "new.env"))
}

func TestTakeLargeSelection(t *testing.T) {
	r := NewTestRepository(t)
	want := []byte(strings.Repeat("large blob\n", (1<<20)/11+1))
	require.Greater(t, len(want), 1<<20)
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "large"), want, 0644))
	require.NoError(t, r.run("add", "large"))
	dst := filepath.Join(t.TempDir(), "dst")
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":large"}})
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dst, "large"))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestTakeCopyConflict(t *testing.T) {
	t.Run("nested symlink escapes worktree", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		for _, name := range []string{"missing external file", "existing external file", "symlink loop"} {
			t.Run(name, func(t *testing.T) {
				r := NewTestRepository(t)
				require.NoError(t, os.MkdirAll(filepath.Join(r.Path, "config", "nested"), 0755))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitignore"), []byte("config/nested/secret\n"), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, "config", "nested", "tracked"), []byte("base"), 0644))
				require.NoError(t, r.run("add", "."))
				require.NoError(t, r.run("commit", "-m", "config"))
				src := filepath.Join(t.TempDir(), "linked")
				require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, "config", "nested", "secret"), []byte("dummy secret"), 0644))
				external := t.TempDir()
				secret := filepath.Join(external, "secret")
				if name == "existing external file" {
					require.NoError(t, os.WriteFile(secret, []byte("original"), 0644))
				}
				require.NoError(t, os.RemoveAll(filepath.Join(src, "config", "nested")))
				target := external
				if name == "symlink loop" {
					target = "nested"
				}
				require.NoError(t, os.Symlink(target, filepath.Join(src, "config", "nested")))
				_, err := git.NewWithContext(t.Context(), src).RunWithContext(t.Context(), "add", "-A", "config")
				require.NoError(t, err)
				dst := filepath.Join(t.TempDir(), "dst")
				m := New(git.NewWithContext(t.Context(), src), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"config/nested/secret"}}}})
				_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":config"}})
				require.ErrorContains(t, err, "copy_files")
				require.NoDirExists(t, dst)
				if name == "existing external file" {
					got, err := os.ReadFile(secret)
					require.NoError(t, err)
					require.Equal(t, "original", string(got))
				} else {
					require.NoFileExists(t, secret)
				}
			})
		}
	})
	t.Run("directory and nonconflicting copy", func(t *testing.T) {
		r := NewTestRepository(t)
		src := filepath.Join(t.TempDir(), "linked")
		require.NoError(t, os.Mkdir(filepath.Join(r.Path, "pkg"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "pkg", "primary"), []byte("base"), 0644))
		require.NoError(t, r.run("add", "pkg/primary"))
		require.NoError(t, r.run("commit", "-m", "primary"))
		require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "pkg", "primary"), []byte("primary"), 0644))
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
		got, err := os.ReadFile(filepath.Join(dst, "pkg", "primary"))
		require.NoError(t, err)
		require.Equal(t, "primary", string(got))
	})
	t.Run("staged deletion", func(t *testing.T) {
		r := NewTestRepository(t)
		src := filepath.Join(t.TempDir(), "src")
		require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
		_, err := git.NewWithContext(t.Context(), src).RunWithContext(t.Context(), "rm", "README.md")
		require.NoError(t, err)
		dst := filepath.Join(t.TempDir(), "dst")
		m := New(git.NewWithContext(t.Context(), src), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"README.md"}}}})
		_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":README.md"}})
		require.ErrorContains(t, err, "copy_files")
		require.NoDirExists(t, dst)
	})
	t.Run("symlink aliases", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		for _, parent := range []bool{false, true} {
			name := "file"
			if parent {
				name = "parent"
			}
			t.Run(name, func(t *testing.T) {
				r := NewTestRepository(t)
				selected, alias := "README.md", "alias"
				if parent {
					require.NoError(t, os.Mkdir(filepath.Join(r.Path, "dir"), 0755))
					require.NoError(t, os.WriteFile(filepath.Join(r.Path, "dir", "file"), []byte("base"), 0644))
					selected, alias = "dir/file", "alias/file"
					require.NoError(t, os.Symlink("dir", filepath.Join(r.Path, "alias")))
				} else {
					require.NoError(t, os.Symlink("README.md", filepath.Join(r.Path, "alias")))
				}
				require.NoError(t, r.run("add", "."))
				require.NoError(t, r.run("commit", "-m", "aliases"))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, selected), []byte("selected"), 0644))
				require.NoError(t, r.run("add", selected))
				m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{alias}}}})
				dst := filepath.Join(t.TempDir(), "dst")
				_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":" + selected}})
				require.ErrorContains(t, err, "copy_files")
				require.NoDirExists(t, dst)
			})
		}
	})
	t.Run("deleted alias target", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		r := NewTestRepository(t)
		require.NoError(t, os.Symlink("README.md", filepath.Join(r.Path, "alias")))
		require.NoError(t, r.run("add", "alias"))
		require.NoError(t, r.run("commit", "-m", "alias"))
		src := filepath.Join(t.TempDir(), "src")
		require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
		_, err := git.NewWithContext(t.Context(), src).RunWithContext(t.Context(), "rm", "README.md")
		require.NoError(t, err)
		m := New(git.NewWithContext(t.Context(), src), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"alias"}}}})
		dst := filepath.Join(t.TempDir(), "dst")
		_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":README.md"}})
		require.ErrorContains(t, err, "copy_files")
		require.NoDirExists(t, dst)
	})
}

func TestTakeNonConflictingCopy(t *testing.T) {
	t.Run("deep ordinary path", func(t *testing.T) {
		r := NewTestRepository(t)
		rel := filepath.Join(filepath.FromSlash(strings.Repeat("d/", 45)), "copied")
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(r.Path, rel)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, rel), []byte("copied content"), 0644))
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{filepath.ToSlash(rel)}}}})
		dst := filepath.Join(t.TempDir(), "dst")
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":README.md"}})
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dst, rel))
		require.NoError(t, err)
		require.Equal(t, "copied content", string(got))
	})
	t.Run("rooted copy follows only internal symlinks", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(src, "alias"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(src, "alias", "file"), []byte("dummy"), 0644))
		require.NoError(t, os.Mkdir(filepath.Join(dst, "real"), 0755))
		require.NoError(t, os.Symlink("real", filepath.Join(dst, "alias")))
		require.Empty(t, copyFileMatchesInRoot(src, dst, []string{"alias/file"}))
		got, err := os.ReadFile(filepath.Join(dst, "real", "file"))
		require.NoError(t, err)
		require.Equal(t, "dummy", string(got))
		require.NoError(t, os.Remove(filepath.Join(dst, "alias")))
		require.NoError(t, os.Symlink(outside, filepath.Join(dst, "alias")))
		require.NotEmpty(t, copyFileMatchesInRoot(src, dst, []string{"alias/file"}))
		require.NoFileExists(t, filepath.Join(outside, "file"))
	})
	t.Run("ignored file", func(t *testing.T) {
		r := NewTestRepository(t)
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitignore"), []byte(".env\n"), 0644))
		require.NoError(t, r.run("add", ".gitignore"))
		require.NoError(t, r.run("commit", "-m", "ignore"))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".env"), []byte("secret"), 0644))
		dst := filepath.Join(t.TempDir(), "dst")
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{".env"}}}})
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:"}})
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(dst, ".env"))
	})
	t.Run("invalid glob skipped", func(t *testing.T) {
		r := NewTestRepository(t)
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"["}}}})
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: filepath.Join(t.TempDir(), "dst"), NewBranch: true, Takes: []string{":README.md"}})
		require.NoError(t, err)
	})
}

func TestTakeFilters(t *testing.T) {
	t.Run("round trip", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell filter")
		}
		for _, selector := range []string{":filtered", ".:filtered"} {
			t.Run(selector, func(t *testing.T) {
				r := NewTestRepository(t)
				require.NoError(t, r.run("config", "filter.example.clean", "sed s/^WORK:/STORE:/"))
				require.NoError(t, r.run("config", "filter.example.smudge", "sed s/^STORE:/WORK:/"))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitattributes"), []byte("filtered filter=example\n"), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, "filtered"), []byte("WORK:old\n"), 0644))
				require.NoError(t, r.run("add", ".gitattributes", "filtered"))
				require.NoError(t, r.run("commit", "-m", "filter"))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, "filtered"), []byte("WORK:new\n"), 0644))
				require.NoError(t, r.run("add", "filtered"))
				dst := filepath.Join(t.TempDir(), "dst")
				m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
				_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{selector}})
				require.NoError(t, err)
				got, err := os.ReadFile(filepath.Join(dst, "filtered"))
				require.NoError(t, err)
				require.Equal(t, "WORK:new\n", string(got))
				out, err := git.NewWithContext(t.Context(), dst).RunWithContext(t.Context(), "diff", "--cached", "--name-only")
				require.NoError(t, err)
				require.Empty(t, out)
			})
		}
	})
	t.Run("lossy", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell filter")
		}
		r := NewTestRepository(t)
		require.NoError(t, r.run("config", "filter.lossy.clean", "tr a-z A-Z"))
		require.NoError(t, r.run("config", "filter.lossy.smudge", "cat"))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitattributes"), []byte("*.filtered filter=lossy\n"), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "one.filtered"), []byte("base"), 0644))
		require.NoError(t, r.run("add", "."))
		require.NoError(t, r.run("commit", "-m", "filters"))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "one.filtered"), []byte("new content"), 0644))
		dst := filepath.Join(t.TempDir(), "dst")
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:one.filtered"}})
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(dst, "one.filtered"))
		require.NoError(t, err)
		require.Equal(t, "NEW CONTENT", string(data))
	})
}

func TestTakeIndexFlagsAndSubmodules(t *testing.T) {
	t.Run("flags and gitlink", func(t *testing.T) {
		for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
			t.Run(flag, func(t *testing.T) {
				r := NewTestRepository(t)
				require.NoError(t, r.run("update-index", flag, "README.md"))
				require.NoError(t, os.WriteFile(filepath.Join(r.Path, "README.md"), []byte("changed"), 0644))
				dst := filepath.Join(t.TempDir(), "dst")
				m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
				_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
				require.ErrorContains(t, err, "--take")
				require.NoDirExists(t, dst)
			})
		}
		t.Run("gitlink", func(t *testing.T) {
			r := NewTestRepository(t)
			g := git.NewWithContext(t.Context(), r.Path)
			sha, err := g.RunWithContext(t.Context(), "rev-parse", "HEAD")
			require.NoError(t, err)
			require.NoError(t, r.run("update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(sha)+",sub"))
			dst := filepath.Join(t.TempDir(), "dst")
			m := New(g, &models.Config{})
			_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":sub"}})
			require.ErrorContains(t, err, "submodule")
			require.NoDirExists(t, dst)
		})
	})
	t.Run("dirty submodule", func(t *testing.T) {
		sub := NewTestRepository(t)
		r := NewTestRepository(t)
		require.NoError(t, r.run("-c", "protocol.file.allow=always", "submodule", "add", sub.Path, "sub"))
		require.NoError(t, r.run("commit", "-am", "add submodule"))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "sub", "README.md"), []byte("dirty"), 0644))
		_, err := captureTakes(t.Context(), r.Path, t.TempDir(), []take{{path: "", disk: true}}, nil, "", nil)
		require.ErrorContains(t, err, "submodule")
	})
	t.Run("raw filename", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("colon in filename")
		}
		r := NewTestRepository(t)
		name := ":160000 filename"
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, name), []byte("new"), 0644))
		_, err := captureTakes(t.Context(), r.Path, t.TempDir(), []take{{path: name, disk: true}}, nil, "", nil)
		require.NoError(t, err)
	})
}

func TestTakeInputRecheck(t *testing.T) {
	for _, kind := range []string{"unselected staged", "selected staged", "mode", "disk"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "mode" && runtime.GOOS == "windows" {
				t.Skip("executable mode")
			}
			r := NewTestRepository(t)
			require.NoError(t, os.WriteFile(filepath.Join(r.Path, "other"), []byte("base"), 0644))
			require.NoError(t, r.run("add", "other"))
			require.NoError(t, r.run("commit", "-m", "other"))
			require.NoError(t, r.run("config", "core.filemode", "true"))
			dst := filepath.Join(t.TempDir(), "dst")
			marker := filepath.Join(t.TempDir(), "setup")
			t.Setenv("KWT_SETUP_MARKER", marker)
			m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{`echo seen > "$KWT_SETUP_MARKER"`}}}})
			create := m.createGit
			m.createGit = func(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
				result, err := create(ctx, opts)
				require.NoError(t, err)
				file := "README.md"
				if kind == "unselected staged" {
					file = "other"
				}
				if kind == "mode" {
					require.NoError(t, os.Chmod(filepath.Join(r.Path, file), 0755))
				} else {
					require.NoError(t, os.WriteFile(filepath.Join(r.Path, file), []byte("change"), 0644))
				}
				if kind != "disk" {
					require.NoError(t, r.run("add", file))
				}
				return result, nil
			}
			selector := ":README.md"
			if kind == "disk" {
				selector = ".:README.md"
			}
			_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{selector}})
			if kind == "unselected staged" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "input changed")
			require.NoFileExists(t, marker)
			require.NoDirExists(t, dst)
			require.Error(t, r.run("show-ref", "--verify", "refs/heads/take"))
		})
	}
}

func TestTakeObjectDirectorySeparator(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("colon in directory name")
	}
	r := NewTestRepository(t)
	root := filepath.Join(t.TempDir(), "repo:objects")
	require.NoError(t, os.Rename(r.Path, root))
	r.Path = root
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.md"), []byte("changed"), 0644))
	dst := filepath.Join(t.TempDir(), "dst")
	m := New(git.NewWithContext(t.Context(), root), &models.Config{})
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "changed", string(got))
}

func TestTakeInputChangesDuringMaterialization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell filter")
	}
	r := NewTestRepository(t)
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitattributes"), []byte("README.md filter=change-source\n"), 0644))
	require.NoError(t, r.run("add", ".gitattributes"))
	require.NoError(t, r.run("commit", "-m", "attributes"))
	file := filepath.Join(r.Path, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("selected"), 0644))
	t.Setenv("KWT_TAKE_SOURCE", file)
	marker := filepath.Join(t.TempDir(), "setup")
	t.Setenv("KWT_SETUP_MARKER", marker)
	dst := filepath.Join(t.TempDir(), "dst")
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{`echo seen > "$KWT_SETUP_MARKER"`}}}})
	create := m.createGit
	m.createGit = func(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
		result, err := create(ctx, opts)
		require.NoError(t, err)
		require.NoError(t, r.run("config", "filter.change-source.smudge", `printf changed > "$KWT_TAKE_SOURCE"; cat`))
		return result, nil
	}
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
	require.ErrorContains(t, err, "input changed")
	require.NoFileExists(t, marker)
	require.NoDirExists(t, dst)
	require.Error(t, r.run("show-ref", "--verify", "refs/heads/take"))
}

func TestTakeDiffContextOverrides(t *testing.T) {
	for _, setting := range []string{"config", "environment"} {
		t.Run(setting, func(t *testing.T) {
			r := NewTestRepository(t)
			file := filepath.Join(r.Path, "README.md")
			require.NoError(t, os.WriteFile(file, []byte("one\ntwo\nthree\nfour\nfive\n"), 0644))
			require.NoError(t, r.run("commit", "-am", "base"))
			require.NoError(t, os.WriteFile(file, []byte("one\ntwo\nchanged\nfour\nfive\n"), 0644))
			if setting == "config" {
				require.NoError(t, r.run("config", "diff.context", "0"))
			} else {
				t.Setenv("GIT_DIFF_OPTS", "--unified=0")
			}
			dst := filepath.Join(t.TempDir(), "dst")
			m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
			_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
			require.NoError(t, err)
			got, err := os.ReadFile(filepath.Join(dst, "README.md"))
			require.NoError(t, err)
			require.Equal(t, "one\ntwo\nchanged\nfour\nfive\n", string(got))
		})
	}
}

func TestTakeCredentialFilters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell filter")
	}
	r := NewTestRepository(t)
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitattributes"), []byte("README.md filter=guard\n"), 0644))
	require.NoError(t, r.run("add", ".gitattributes"))
	require.NoError(t, r.run("commit", "-m", "attributes"))
	dst := filepath.Join(t.TempDir(), "dst")
	require.NoError(t, r.run("worktree", "add", "-b", "dest", dst))
	guard := `test -z "$KWT_GITHUB_TOKEN$KWT_FLEET_TOKEN$CUSTOM_TOKEN" || exit 1; cat`
	require.NoError(t, r.run("config", "filter.guard.clean", guard))
	require.NoError(t, r.run("config", "filter.guard.smudge", guard))
	require.NoError(t, r.run("config", "filter.guard.required", "true"))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "README.md"), []byte("changed\n"), 0644))
	t.Setenv("KWT_GITHUB_TOKEN", "synthetic")
	t.Setenv("KWT_FLEET_TOKEN", "synthetic")
	t.Setenv("CUSTOM_TOKEN", "synthetic")
	cfg := &models.Config{Fleet: models.FleetConfig{TokenEnv: "CUSTOM_TOKEN"}}
	m := New(git.NewWithContext(t.Context(), r.Path), cfg)
	dir := t.TempDir()
	patch := filepath.Join(dir, "patch")
	takes := []take{{path: "README.md", disk: true}}
	snap, err := captureTakes(t.Context(), r.Path, dir, takes, nil, patch, cfg)
	require.NoError(t, err)
	_, err = m.applyTakes(t.Context(), r.Path, dst, patch, takes, snap)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "changed\n", string(got))
}

func TestTakeCopyCaseAlias(t *testing.T) {
	r := NewTestRepository(t)
	dst := filepath.Join(t.TempDir(), "dst")
	require.NoError(t, r.run("worktree", "add", "-b", "dest", dst))
	selected := filepath.Join(dst, "README.md")
	alias := filepath.Join(dst, "readme.md")
	a, err := os.Stat(selected)
	require.NoError(t, err)
	b, err := os.Stat(alias)
	if os.IsNotExist(err) {
		t.Skip("case-sensitive filesystem")
	}
	require.NoError(t, err)
	require.True(t, os.SameFile(a, b))
	// A copy selected from the primary checkout can use another spelling.
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "readme.md"), []byte("copy"), 0644))
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"readme.md"}}}})
	patch := filepath.Join(t.TempDir(), "patch")
	require.NoError(t, os.WriteFile(patch, nil, 0600))
	takes := []take{{path: "README.md"}}
	snap, err := captureTakes(t.Context(), r.Path, filepath.Dir(patch), takes, nil, "", m.config)
	require.NoError(t, err)
	_, err = m.applyTakes(t.Context(), r.Path, dst, patch, takes, snap)
	require.ErrorContains(t, err, "copy_files")
}

func TestTakeAliasCandidates(t *testing.T) {
	index := newTakeAliasIndex(map[string]bool{"Dir/Café": true, "other": true}, []take{{path: "Dir"}})
	require.Equal(t, []string{"Dir/Café"}, index.candidates("dir/Cafe\u0301/child"))
	require.Empty(t, index.candidates("other"))
}

func TestTakeSelectedSymlinkCopyTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	r := NewTestRepository(t)
	require.NoError(t, os.Symlink("README.md", filepath.Join(r.Path, "alias")))
	require.NoError(t, r.run("add", "alias"))
	require.NoError(t, r.run("commit", "-m", "alias"))
	dst := filepath.Join(t.TempDir(), "dst")
	require.NoError(t, r.run("worktree", "add", "-b", "dest", dst))
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"README.md"}}}})
	patch := filepath.Join(t.TempDir(), "patch")
	require.NoError(t, os.WriteFile(patch, nil, 0600))
	takes := []take{{path: "alias"}}
	snap, err := captureTakes(t.Context(), r.Path, filepath.Dir(patch), takes, nil, "", m.config)
	require.NoError(t, err)
	_, err = m.applyTakes(t.Context(), r.Path, dst, patch, takes, snap)
	require.ErrorContains(t, err, "copy_files")
}
