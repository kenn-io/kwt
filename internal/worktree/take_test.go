package worktree

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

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

// Git trusts an entry's recorded size and time unless the index is as old as
// the entry. A rewrite in the same second as git add leaves exactly that state.
func TestTakeFileRewrittenJustAfterStaging(t *testing.T) {
	for _, tc := range []struct{ name, selector, attributes, want string }{
		{"staged version", ":README.md", "", "staged"},
		{"disk version", ".:README.md", "", "edited"},
		{"disk version with line-ending conversion", ".:README.md", "README.md text\n", "edited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewTestRepository(t)
			require.NoError(t, r.run("config", "core.trustctime", "false"))
			gitDir := filepath.Join(r.Path, ".git")
			require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "info"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "info", "attributes"), []byte(tc.attributes), 0644))
			file := filepath.Join(r.Path, "README.md")
			second := time.Now().Add(-time.Hour).Truncate(time.Second)
			write := func(content string) {
				t.Helper()
				require.NoError(t, os.WriteFile(file, []byte(content), 0644))
				require.NoError(t, os.Chtimes(file, second, second))
			}
			write("staged")
			require.NoError(t, r.run("add", "README.md"))
			require.NoError(t, os.Chtimes(filepath.Join(gitDir, "index"), second, second))
			write("edited")

			dst := filepath.Join(t.TempDir(), "dst")
			m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
			_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{tc.selector}})
			require.NoError(t, err)
			got, err := os.ReadFile(filepath.Join(dst, "README.md"))
			require.NoError(t, err)
			require.Equal(t, tc.want, string(got))
		})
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
	write("private", "token")
	write(".gitattributes", "*.txt text eol=crlf\n")
	write("rules.txt", "line\n")
	require.NoError(t, os.Chmod(filepath.Join(r.Path, ".gitattributes"), 0600))
	require.NoError(t, os.Chmod(filepath.Join(r.Path, "rules.txt"), 0666))
	// One private file is new and one is tracked.
	require.NoError(t, os.Chmod(filepath.Join(r.Path, "private"), 0600))
	require.NoError(t, os.Chmod(filepath.Join(r.Path, "binary"), 0640))
	dst := filepath.Join(t.TempDir(), "dst")
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{
		Repository: "**", SetupCommands: []string{"test ! -e README.md && test -x run && test -L link && test -f extra && test ! -e ignored && cp binary observed"},
	}}})
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:"}})
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dst, "observed"))
	require.NoError(t, err)
	require.Equal(t, []byte("new\x00data"), got)
	for file, want := range map[string]os.FileMode{"private": 0600, "binary": 0640, ".gitattributes": 0600} {
		info, err := os.Stat(filepath.Join(dst, file))
		require.NoError(t, err)
		require.Equal(t, want, info.Mode().Perm(), file)
	}
	got, err = os.ReadFile(filepath.Join(dst, "rules.txt"))
	require.NoError(t, err)
	require.Equal(t, "line\r\n", string(got), "a private .gitattributes still applies")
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
	dir := t.TempDir()
	_, err = captureTakes(t.Context(), r.Path, dir, []take{{path: "new", disk: true}}, filepath.Join(dir, "patch"), nil)
	require.NoError(t, err)
	after, err := g.RunWithContext(t.Context(), "count-objects")
	require.NoError(t, err)
	require.Equal(t, before, after)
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

// The primary checkout and the source worktree each hold their own uncommitted
// version. Copies leave tracked files to the selection; only a new file can
// clash. Either way both checkouts stay as they were.
func TestTakeCopyConflict(t *testing.T) {
	for _, tc := range []struct {
		name, selector, file, source string
		stage, clash                 bool
	}{
		{name: "selected file equals HEAD", selector: ".:pkg", file: "pkg/file", source: "base"},
		{name: "disk change", selector: ".:pkg", file: "pkg/file", source: "changed"},
		{name: "staged change", selector: ":pkg/file", file: "pkg/file", source: "changed", stage: true},
		{name: "new file", selector: ".:pkg/new", file: "pkg/new", source: "added", clash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewTestRepository(t)
			require.NoError(t, os.Mkdir(filepath.Join(r.Path, "pkg"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(r.Path, "pkg", "file"), []byte("base"), 0644))
			require.NoError(t, r.run("add", "pkg/file"))
			require.NoError(t, r.run("commit", "-m", "base"))
			src := filepath.Join(t.TempDir(), "linked")
			require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
			require.NoError(t, os.WriteFile(filepath.Join(r.Path, tc.file), []byte("primary"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(src, tc.file), []byte(tc.source), 0644))
			g := git.NewWithContext(t.Context(), src)
			if tc.stage {
				_, err := g.RunWithContext(t.Context(), "add", tc.file)
				require.NoError(t, err)
			}
			index, err := g.RunWithContext(t.Context(), "ls-files", "--stage")
			require.NoError(t, err)
			marker := filepath.Join(t.TempDir(), "setup")
			t.Setenv("KWT_SETUP_MARKER", marker)
			m := New(g, &models.Config{RepositorySettings: []models.RepositorySetting{{
				Repository: "**", CopyFiles: []string{tc.file}, SetupCommands: []string{`echo seen > "$KWT_SETUP_MARKER"`},
			}}})
			dst := filepath.Join(t.TempDir(), "dst")
			_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{tc.selector}})
			if tc.clash {
				require.ErrorContains(t, err, "copy_files")
				require.ErrorContains(t, err, tc.file)
				require.NoFileExists(t, marker)
				require.NoDirExists(t, dst)
				require.Error(t, r.run("show-ref", "--verify", "refs/heads/take"))
			} else {
				require.NoError(t, err)
				got, err := os.ReadFile(filepath.Join(dst, tc.file))
				require.NoError(t, err)
				require.Equal(t, tc.source, string(got))
			}

			for root, want := range map[string]string{r.Path: "primary", src: tc.source} {
				got, err := os.ReadFile(filepath.Join(root, tc.file))
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
			after, err := g.RunWithContext(t.Context(), "ls-files", "--stage")
			require.NoError(t, err)
			require.Equal(t, index, after)
		})
	}
	t.Run("copy reaches a selected file through a link", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		r := NewTestRepository(t)
		file := filepath.Join(r.Path, "dir", "file")
		require.NoError(t, os.Mkdir(filepath.Join(r.Path, "dir"), 0755))
		require.NoError(t, os.WriteFile(file, []byte("base"), 0644))
		require.NoError(t, os.Symlink("dir", filepath.Join(r.Path, "alias")))
		require.NoError(t, r.run("add", "."))
		require.NoError(t, r.run("commit", "-m", "alias"))
		require.NoError(t, os.WriteFile(file, []byte("staged"), 0644))
		require.NoError(t, r.run("add", "dir/file"))
		require.NoError(t, os.WriteFile(file, []byte("disk"), 0644))
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"alias/file"}}}})
		dst := filepath.Join(t.TempDir(), "dst")
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":dir/file"}})
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dst, "dir", "file"))
		require.NoError(t, err)
		require.Equal(t, "staged", string(got))
		got, err = os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, "disk", string(got))
	})
}

// The selection turns a directory into a link that leaves the worktree. A
// copy_files match beneath it must not reach the link's target.
func TestTakeCopyStaysInsideWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	r := NewTestRepository(t)
	require.NoError(t, os.Mkdir(filepath.Join(r.Path, "config"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitignore"), []byte("local.conf\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "config", "tracked"), []byte("base"), 0644))
	require.NoError(t, r.run("add", "."))
	require.NoError(t, r.run("commit", "-m", "config"))
	src := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "config", "local.conf"), []byte("primary"), 0644))
	external := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(external, "local.conf"), []byte("original"), 0644))
	require.NoError(t, os.RemoveAll(filepath.Join(src, "config")))
	require.NoError(t, os.Symlink(external, filepath.Join(src, "config")))

	m := New(git.NewWithContext(t.Context(), src), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"config/local.conf"}}}})
	dst := filepath.Join(t.TempDir(), "dst")
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:config"}})
	require.NoError(t, err)
	target, err := os.Readlink(filepath.Join(dst, "config"))
	require.NoError(t, err)
	require.Equal(t, external, target)
	got, err := os.ReadFile(filepath.Join(external, "local.conf"))
	require.NoError(t, err)
	require.Equal(t, "original", string(got))
}

func TestTakeSelectedFileSavedDuringCreation(t *testing.T) {
	r := NewTestRepository(t)
	file := filepath.Join(r.Path, "README.md")
	require.NoError(t, os.WriteFile(file, []byte("selected"), 0644))
	m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
	create := m.createGit
	m.createGit = func(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
		require.NoError(t, os.WriteFile(file, []byte("later"), 0644))
		return create(ctx, opts)
	}
	dst := filepath.Join(t.TempDir(), "dst")
	_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
	require.NoError(t, err)
	for path, want := range map[string]string{filepath.Join(dst, "README.md"): "selected", file: "later"} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}

// A primary checkout can itself be a linked worktree, whose .git is a file.
func TestTakeKeepsOwnGitFile(t *testing.T) {
	r := NewTestRepository(t)
	root := t.TempDir()
	require.NoError(t, r.run("clone", "--bare", r.Path, filepath.Join(root, ".bare")))
	bare := git.NewWithContext(t.Context(), filepath.Join(root, ".bare"))
	primary := filepath.Join(root, "main")
	_, err := bare.RunWithContext(t.Context(), "worktree", "add", primary, "main")
	require.NoError(t, err)
	file := filepath.Join(primary, "README.md")
	primaryGit := git.NewWithContext(t.Context(), primary)
	copies := []string{".*"}
	if runtime.GOOS != "windows" {
		// A tracked link leads to the same .git file under another name.
		require.NoError(t, os.Symlink(".git", filepath.Join(primary, "pointer")))
		_, err = primaryGit.RunWithContext(t.Context(), "add", "pointer")
		require.NoError(t, err)
		_, err = primaryGit.RunWithContext(t.Context(), "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "link")
		require.NoError(t, err)
		copies = append(copies, "pointer")
	}
	require.NoError(t, os.WriteFile(file, []byte("selected"), 0644))
	m := New(primaryGit, &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: copies}}})
	dst := filepath.Join(root, "take")
	_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:README.md"}})
	require.NoError(t, err)
	branch, err := git.NewWithContext(t.Context(), dst).RunWithContext(t.Context(), "symbolic-ref", "--short", "HEAD")
	require.NoError(t, err)
	require.Equal(t, "take", strings.TrimSpace(branch))
	got, err := os.ReadFile(filepath.Join(dst, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "selected", string(got))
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
	t.Run("ignored file through a folder link", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks")
		}
		r := NewTestRepository(t)
		require.NoError(t, os.Mkdir(filepath.Join(r.Path, "real"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "real", "tracked"), []byte("base"), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitignore"), []byte("local.conf\n"), 0644))
		require.NoError(t, os.Symlink("real", filepath.Join(r.Path, "link")))
		require.NoError(t, r.run("add", "."))
		require.NoError(t, r.run("commit", "-m", "link"))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "real", "local.conf"), []byte("copied"), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "README.md"), []byte("selected"), 0644))
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"link/local.conf"}}}})
		dst := filepath.Join(t.TempDir(), "dst")
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:"}})
		require.NoError(t, err)
		for file, want := range map[string]string{"real/local.conf": "copied", "README.md": "selected"} {
			got, err := os.ReadFile(filepath.Join(dst, file))
			require.NoError(t, err)
			require.Equal(t, want, string(got))
		}
	})
	t.Run("deleted file with an unchanged copy", func(t *testing.T) {
		r := NewTestRepository(t)
		src := filepath.Join(t.TempDir(), "src")
		require.NoError(t, r.run("worktree", "add", "-b", "linked", src))
		_, err := git.NewWithContext(t.Context(), src).RunWithContext(t.Context(), "rm", "README.md")
		require.NoError(t, err)
		m := New(git.NewWithContext(t.Context(), src), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"README.md"}}}})
		dst := filepath.Join(t.TempDir(), "dst")
		_, err = m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":README.md"}})
		require.NoError(t, err)
		require.NoFileExists(t, filepath.Join(dst, "README.md"))
		require.FileExists(t, filepath.Join(r.Path, "README.md"))
	})
	t.Run("tracked file outside the selection", func(t *testing.T) {
		r := NewTestRepository(t)
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "local"), []byte("base"), 0644))
		require.NoError(t, r.run("add", "local"))
		require.NoError(t, r.run("commit", "-m", "local"))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "local"), []byte("primary"), 0644))
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{RepositorySettings: []models.RepositorySetting{{Repository: "**", CopyFiles: []string{"local"}}}})
		dst := filepath.Join(t.TempDir(), "dst")
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{":README.md"}})
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dst, "local"))
		require.NoError(t, err)
		require.Equal(t, "base", string(got))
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
		dir := t.TempDir()
		_, err := captureTakes(t.Context(), r.Path, dir, []take{{path: "", disk: true}}, filepath.Join(dir, "patch"), nil)
		require.ErrorContains(t, err, "submodule")
	})
	t.Run("untracked nested repository", func(t *testing.T) {
		r := NewTestRepository(t)
		require.NoError(t, r.run("worktree", "add", "-b", "agent", "nested"))
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, "nested-notes"), []byte("mine"), 0644))
		dst := filepath.Join(t.TempDir(), "dst")
		m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{})
		_, err := m.Create(t.Context(), CreateOptions{Branch: "take", Path: dst, NewBranch: true, Takes: []string{".:"}})
		require.NoError(t, err)
		require.NoDirExists(t, filepath.Join(dst, "nested"))
		require.FileExists(t, filepath.Join(dst, "nested-notes"))
	})
	t.Run("raw filename", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("colon in filename")
		}
		r := NewTestRepository(t)
		name := ":160000 filename"
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, name), []byte("new"), 0644))
		dir := t.TempDir()
		_, err := captureTakes(t.Context(), r.Path, dir, []take{{path: name, disk: true}}, filepath.Join(dir, "patch"), nil)
		require.NoError(t, err)
	})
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

// Hooks, filters, and setup commands can run programs from the checkout, so
// none of them may see kwt's tokens.
func TestCreateHidesCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell hooks and filters")
	}
	for _, tc := range []struct {
		name  string
		takes []string
		ran   []string
	}{
		{"new branch", nil, []string{"hook", "setup"}},
		{"take", []string{".:filtered"}, []string{"filter", "hook", "setup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewTestRepository(t)
			logs := t.TempDir()
			record := filepath.Join(t.TempDir(), "record")
			require.NoError(t, os.WriteFile(record, []byte("#!/bin/sh\nprintf '%s' \"$KWT_GITHUB_TOKEN$CUSTOM_FLEET_TOKEN\" >> '"+logs+"'/\"$1\"\n"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".git", "hooks", "post-checkout"), []byte("#!/bin/sh\n'"+record+"' hook\n"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitattributes"), []byte("filtered filter=example\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(r.Path, "filtered"), []byte("old\n"), 0600))
			require.NoError(t, r.run("add", "."))
			require.NoError(t, r.run("commit", "-m", "filtered"))
			require.NoError(t, r.run("config", "filter.example.clean", "'"+record+"' filter; cat"))
			require.NoError(t, os.WriteFile(filepath.Join(r.Path, "filtered"), []byte("changed\n"), 0600))
			t.Setenv("KWT_GITHUB_TOKEN", "github-secret")
			t.Setenv("CUSTOM_FLEET_TOKEN", "fleet-secret")
			m := New(git.NewWithContext(t.Context(), r.Path), &models.Config{
				Fleet:              models.FleetConfig{TokenEnv: "CUSTOM_FLEET_TOKEN"},
				RepositorySettings: []models.RepositorySetting{{Repository: "**", SetupCommands: []string{"'" + record + "' setup"}}},
			})

			_, err := m.Create(t.Context(), CreateOptions{Branch: "topic", Path: filepath.Join(t.TempDir(), "dst"), NewBranch: true, Takes: tc.takes})

			require.NoError(t, err)
			for _, name := range tc.ran {
				seen, err := os.ReadFile(filepath.Join(logs, name))
				require.NoError(t, err, "%s did not run", name)
				require.Empty(t, string(seen), name)
			}
		})
	}
}
