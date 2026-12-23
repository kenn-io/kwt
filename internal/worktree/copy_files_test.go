package worktree

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/filesystem"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
)

func TestCopyFilesWithGlob(t *testing.T) {
	tests := []struct {
		name        string
		dirs        []string
		files       map[string]string
		patterns    []string
		expected    []string
		notExpected []string
	}{
		{
			name: "single file and wildcard",
			dirs: []string{"templates", "config"},
			files: map[string]string{
				"templates/.env.example": "env",
				"config/a.json":          "a",
				"config/b.json":          "b",
			},
			patterns: []string{"templates/.env.example", "config/*.json"},
			expected: []string{
				"templates/.env.example",
				"config/a.json",
				"config/b.json",
			},
		},
		{
			name: "double star recursive",
			dirs: []string{"configs", "configs/dev", "configs/dev/secrets", "other"},
			files: map[string]string{
				"configs/base.yaml":           "base",
				"configs/dev/app.yaml":        "app",
				"configs/dev/secrets/db.yaml": "db",
				"other/ignore.txt":            "ignore",
			},
			patterns: []string{"configs/**"},
			expected: []string{
				"configs/base.yaml",
				"configs/dev/app.yaml",
				"configs/dev/secrets/db.yaml",
			},
			notExpected: []string{"other/ignore.txt"},
		},
		{
			name: "double star with suffix filter",
			dirs: []string{"templates/layouts", "templates/partials/common", "src"},
			files: map[string]string{
				"templates/base.tmpl":                "base",
				"templates/layouts/main.tmpl":        "main",
				"templates/partials/common/nav.tmpl": "nav",
				"templates/README.md":                "readme",
				"src/main.go":                        "go",
			},
			patterns: []string{"templates/**/*.tmpl"},
			expected: []string{
				"templates/base.tmpl",
				"templates/layouts/main.tmpl",
				"templates/partials/common/nav.tmpl",
			},
			notExpected: []string{"templates/README.md", "src/main.go"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srcDir := t.TempDir()
			dstDir := t.TempDir()

			// Create directories
			for _, dir := range tt.dirs {
				if err := os.MkdirAll(filepath.Join(srcDir, dir), 0755); err != nil {
					t.Fatalf("failed to create dir %s: %v", dir, err)
				}
			}

			// Create files
			for path, content := range tt.files {
				if err := os.WriteFile(filepath.Join(srcDir, path), []byte(content), 0644); err != nil {
					t.Fatalf("failed to write %s: %v", path, err)
				}
			}

			fs := filesystem.NewStandardFileSystem()
			errs := CopyFilesWithGlob(fs, srcDir, dstDir, tt.patterns, CopyProtection{})
			if len(errs) != 0 {
				t.Errorf("expected no errors, got %v", errs)
			}

			// Check expected files exist
			for _, rel := range tt.expected {
				path := filepath.Join(dstDir, rel)
				if _, err := os.Stat(path); err != nil {
					t.Errorf("expected %s to be copied, err: %v", rel, err)
				}
			}

			// Check notExpected files don't exist
			for _, rel := range tt.notExpected {
				path := filepath.Join(dstDir, rel)
				if _, err := os.Stat(path); err == nil {
					t.Errorf("expected %s to NOT be copied", rel)
				}
			}
		})
	}
}

func TestCopyFilesStayInsideDestination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	for _, tc := range []struct {
		name, link string
		inside     bool
	}{
		{"internal directory link", "alias", true},
		{"external directory link", "alias", false},
		{"external file link", "alias/file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(src, "alias"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(src, "alias", "file"), []byte("copied"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(outside, "file"), []byte("original"), 0644))
			require.NoError(t, os.Mkdir(filepath.Join(dst, "real"), 0755))
			target := outside
			switch {
			case tc.inside:
				target = "real"
			case tc.link == "alias/file":
				require.NoError(t, os.Mkdir(filepath.Join(dst, "alias"), 0755))
				target = filepath.Join(outside, "file")
			}
			require.NoError(t, os.Symlink(target, filepath.Join(dst, tc.link)))

			errs := CopyFilesWithGlob(filesystem.NewStandardFileSystem(), src, dst, []string{"alias/*"}, CopyProtection{})
			if tc.inside {
				require.Empty(t, errs)
				got, err := os.ReadFile(filepath.Join(dst, "real", "file"))
				require.NoError(t, err)
				require.Equal(t, "copied", string(got))
			} else {
				require.Len(t, errs, 1)
			}
			got, err := os.ReadFile(filepath.Join(outside, "file"))
			require.NoError(t, err)
			require.Equal(t, "original", string(got))
		})
	}
}

// writeCopyFixture writes files, named by slash paths, beneath root.
func writeCopyFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0644))
	}
}

// copiedFiles returns the contents of every file beneath root by slash path.
func copiedFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(content)
		return err
	}))
	return files
}

func TestCopyFilesCopiesFolders(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeCopyFixture(t, src, map[string]string{
		".vscode/settings.json": "editor",
		"config/app.toml":       "app",
		"config/dev/db.toml":    "db",
		"other":                 "other",
	})
	errs := CopyFilesWithGlob(filesystem.NewStandardFileSystem(), src, dst, []string{".vscode", "config/"}, CopyProtection{})
	require.Empty(t, errs)
	require.Equal(t, map[string]string{
		".vscode/settings.json": "editor",
		"config/app.toml":       "app",
		"config/dev/db.toml":    "db",
	}, copiedFiles(t, dst))
}

// Links between folders can form cycles, so only a link that a pattern names is
// followed.
func TestCopyFilesFolderLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	for _, tc := range []struct {
		pattern string
		want    map[string]string
		links   bool
	}{
		{"a", map[string]string{"a/b/file": "file"}, true},
		{"**", map[string]string{"a/b/file": "file"}, true},
		{"**/file", map[string]string{"a/b/file": "file"}, false},
		{"a/b", map[string]string{"a/b/file": "file"}, true},
		{"a/b/editor", map[string]string{"a/b/editor/settings": "shared"}, false},
		{"a/b/editor/**", map[string]string{"a/b/editor/settings": "shared"}, false},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			src, dst, shared := t.TempDir(), t.TempDir(), t.TempDir()
			writeCopyFixture(t, src, map[string]string{"a/b/file": "file"})
			writeCopyFixture(t, shared, map[string]string{"settings": "shared"})
			for name, target := range map[string]string{"editor": shared, "self": ".", "up": ".."} {
				require.NoError(t, os.Symlink(target, filepath.Join(src, "a", "b", name)))
			}
			errs := CopyFilesWithGlob(filesystem.NewStandardFileSystem(), src, dst, []string{tc.pattern}, CopyProtection{})
			require.Equal(t, tc.want, copiedFiles(t, dst))
			if tc.links {
				// One line for all of them, however many there are.
				require.Len(t, errs, 1)
				require.ErrorContains(t, errs[0], "3 links to folders")
			} else {
				require.Empty(t, errs)
			}
		})
	}
}

func TestCopyFilesWarnsWhenPatternMatchesNothing(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeCopyFixture(t, src, map[string]string{"local.conf": "local"})
	errs := CopyFilesWithGlob(filesystem.NewStandardFileSystem(), src, dst, []string{"local.conf", "lcoal.conf", "missing/**"}, CopyProtection{})
	require.Len(t, errs, 2)
	require.ErrorContains(t, errs[0], "lcoal.conf")
	require.ErrorContains(t, errs[1], "missing/**")
	require.Equal(t, map[string]string{"local.conf": "local"}, copiedFiles(t, dst))
}

func TestCopyFilesSkipsGitDirectorySilently(t *testing.T) {
	local := map[string]string{".git": "pointer", "local/config": "local"}
	untouched := map[string]string{".git": "pointer"}
	for _, tc := range []struct {
		pattern string
		want    map[string]string
	}{
		{"**/config", local},
		{"**", local},
		{"*", local},
		{".", local},
		{".*", untouched},
		{".git", untouched},
		{".git/config", untouched},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			writeCopyFixture(t, src, map[string]string{
				".git/config": "git", ".git/hooks/hook": "hook", "local/config": "local",
			})
			writeCopyFixture(t, dst, map[string]string{".git": "pointer"})
			errs := CopyFilesWithGlob(filesystem.NewStandardFileSystem(), src, dst, []string{tc.pattern}, CopyProtection{})
			require.Empty(t, errs)
			require.Equal(t, tc.want, copiedFiles(t, dst))
		})
	}
}

// A sparse checkout leaves tracked files out of the new worktree.
func TestCopyFilesDoesNotAddMissingTrackedFile(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeCopyFixture(t, src, map[string]string{"cfg/app.json": "source", "cfg/local.json": "local"})
	errs := CopyFilesWithGlob(filesystem.NewStandardFileSystem(), src, dst, []string{"cfg"}, CopyProtection{Tracked: []string{"cfg/app.json"}})
	require.Empty(t, errs)
	require.Equal(t, map[string]string{"cfg/local.json": "local"}, copiedFiles(t, dst))
}

func createWithCopyFiles(t *testing.T, repo *TestRepository, dst string, setting models.RepositorySetting) {
	t.Helper()
	setting.Repository = "**"
	manager := New(git.NewWithContext(t.Context(), repo.Path), &models.Config{RepositorySettings: []models.RepositorySetting{setting}})
	_, err := manager.Create(t.Context(), CreateOptions{Branch: "copy", Path: dst, NewBranch: true})
	require.NoError(t, err)
}

func TestCreateRunsCopiedTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bits")
	}
	repo := NewTestRepository(t)
	writeCopyFixture(t, repo.Path, map[string]string{"templates/tool": "#!/bin/sh\necho ready\n", "templates/data": "data"})
	require.NoError(t, os.Chmod(filepath.Join(repo.Path, "templates", "tool"), 0755))
	dst := filepath.Join(t.TempDir(), "dst")
	createWithCopyFiles(t, repo, dst, models.RepositorySetting{
		CopyFiles: []string{"templates/**"}, SetupCommands: []string{"./templates/tool > tool-out"},
	})
	require.Equal(t, "ready\n", copiedFiles(t, dst)["tool-out"])
	info, err := os.Stat(filepath.Join(dst, "templates", "data"))
	require.NoError(t, err)
	require.Zero(t, info.Mode()&0111)
}

func TestCreateKeepsTrackedFiles(t *testing.T) {
	repo := NewTestRepository(t)
	writeCopyFixture(t, repo.Path, map[string]string{"cfg/app.json": "main", ".gitignore": "local.json\n"})
	patterns := []string{"cfg/*.json"}
	if runtime.GOOS != "windows" {
		// The new worktree reaches cfg through a link; the source has a real folder.
		require.NoError(t, os.Symlink("cfg", filepath.Join(repo.Path, "alias")))
		patterns = append(patterns, "alias/*")
	}
	require.NoError(t, repo.run("add", "."))
	require.NoError(t, repo.run("commit", "-m", "config"))
	repo.CreateBranch(t, "experiment")
	source := map[string]string{"cfg/app.json": "experiment", "cfg/local.json": "local"}
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Remove(filepath.Join(repo.Path, "alias")))
		source["alias/app.json"] = "experiment"
	}
	writeCopyFixture(t, repo.Path, source)
	require.NoError(t, repo.run("add", "-A"))
	require.NoError(t, repo.run("commit", "-m", "experiment"))

	dst := filepath.Join(t.TempDir(), "dst")
	createWithCopyFiles(t, repo, dst, models.RepositorySetting{CopyFiles: patterns})
	for name, want := range map[string]string{"app.json": "main", "local.json": "local"} {
		got, err := os.ReadFile(filepath.Join(dst, "cfg", name))
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
	require.Empty(t, gitOutput(t, dst, "status", "--porcelain"))
}

func TestCreateSkipsOtherWorktrees(t *testing.T) {
	for _, pattern := range []string{"**/local.conf", "worktrees", "*"} {
		t.Run(pattern, func(t *testing.T) {
			repo := NewTestRepository(t)
			first := filepath.Join(repo.Path, "worktrees", "first")
			nested := filepath.Join(first, "worktrees", "nested")
			require.NoError(t, repo.run("worktree", "add", "-b", "first", first))
			require.NoError(t, repo.run("worktree", "add", "-b", "nested", nested))
			for _, root := range []string{repo.Path, first, nested} {
				writeCopyFixture(t, root, map[string]string{"pkg/local.conf": "local"})
			}
			writeCopyFixture(t, repo.Path, map[string]string{"worktrees/shared/local.conf": "shared"})

			// The destination is itself a registered worktree inside the source.
			dst := filepath.Join(repo.Path, "worktrees", "copy")
			createWithCopyFiles(t, repo, dst, models.RepositorySetting{CopyFiles: []string{pattern}})
			got := copiedFiles(t, filepath.Join(dst, "worktrees"))
			require.Equal(t, map[string]string{"shared/local.conf": "shared"}, got)
		})
	}
}

func TestCreateCopiesWithSeparateGitDir(t *testing.T) {
	repo := NewTestRepository(t)
	root := t.TempDir()
	source := &TestRepository{Path: filepath.Join(root, "main"), t: t}
	require.NoError(t, repo.run("clone", "--separate-git-dir", filepath.Join(root, "admin"), repo.Path, source.Path))
	writeCopyFixture(t, source.Path, map[string]string{".localrc": "local"})
	dst := filepath.Join(root, "dst")
	createWithCopyFiles(t, source, dst, models.RepositorySetting{CopyFiles: []string{".*"}})
	got, err := os.ReadFile(filepath.Join(dst, ".localrc"))
	require.NoError(t, err)
	require.Equal(t, "local", string(got))
	require.Equal(t, "copy", gitOutput(t, dst, "symbolic-ref", "--short", "HEAD"))
}

// The root of a bare repository is its Git directory, not a checkout.
func TestCreateCopiesNothingFromBareRepository(t *testing.T) {
	repo := NewTestRepository(t)
	root := t.TempDir()
	bare := &TestRepository{Path: filepath.Join(root, "project.git"), t: t}
	require.NoError(t, repo.run("clone", "--bare", repo.Path, bare.Path))
	dst := filepath.Join(root, "dst")
	createWithCopyFiles(t, bare, dst, models.RepositorySetting{CopyFiles: []string{"*", "**/config"}})
	require.Empty(t, gitOutput(t, dst, "status", "--porcelain", "--ignored"))
}
