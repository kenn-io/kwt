package maintenance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
)

// missingFixture is one real repository with linked worktrees in a separate
// base directory, inspected and repaired the way kwt doctor does it.
type missingFixture struct {
	root, repo, base string
	currentPath      string
	entries          []*registry.WorktreeEntry
	registrations    []config.ProjectRegistration
}

func newMissingFixture(t *testing.T, worktrees ...string) *missingFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := &missingFixture{
		root: root, repo: filepath.Join(root, "src", "widget"),
		base: filepath.Join(root, "drive", "worktrees"),
	}
	f.createRepository(t)
	require.NoError(t, os.MkdirAll(filepath.Join(f.base, "widget"), 0o755))
	for _, name := range worktrees {
		runMaintenanceGit(t, f.repo, "worktree", "add", "-b", name, f.worktree(name))
	}
	f.registrations = []config.ProjectRegistration{
		projectRegistration("github.com/acme/widget", f.repo, f.repo),
	}
	return f
}

func (f *missingFixture) createRepository(t *testing.T) {
	t.Helper()
	require.NoError(t, os.MkdirAll(f.repo, 0o755))
	runMaintenanceGit(t, f.repo, "init", "-b", "main")
	runMaintenanceGit(t, f.repo, "config", "user.name", "Test User")
	runMaintenanceGit(t, f.repo, "config", "user.email", "test@example.com")
	runMaintenanceGit(t, f.repo, "remote", "add", "origin", "https://github.com/acme/widget.git")
	runMaintenanceGit(t, f.repo, "commit", "--allow-empty", "-m", "initial")
}

func (f *missingFixture) worktree(name string) string {
	return filepath.Join(f.base, "widget", name)
}

func (f *missingFixture) stageFile(t *testing.T, worktree string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "staged.txt"), []byte("work\n"), 0o644))
	runMaintenanceGit(t, worktree, "add", "staged.txt")
}

func (f *missingFixture) inspect(t *testing.T) Report {
	t.Helper()
	projects := make([]models.Project, len(f.registrations))
	for index := range f.registrations {
		projects[index] = f.registrations[index].Effective
	}
	inspector := NewInspector(&models.Config{
		Projects: projects, Worktree: models.WorktreeConfig{BaseDir: f.base},
	}, f.entries, f.registrations)
	inspector.CurrentPath = f.currentPath
	report, err := inspector.Inspect(t.Context())
	require.NoError(t, err)
	return report
}

func (f *missingFixture) fix(t *testing.T, report Report) (unregistered []string) {
	t.Helper()
	fixer := &Fixer{
		RegistryEntries: f.entries,
		Registry: &fakeRegistryMutator{
			unregister: func(path, _ string) (bool, error) {
				unregistered = append(unregistered, path)
				return true, nil
			},
		},
	}
	require.NoError(t, fixer.Fix(t.Context(), report))
	return unregistered
}

func (f *missingFixture) hasRecord(t *testing.T, name string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(f.repo, ".git", "worktrees", name))
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	return err == nil
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	output, err := gitadapter.NewWithContext(t.Context(), dir).RunCommand(args...)
	require.NoError(t, err)
	return output
}

func findingsAt(report Report, path string) []Finding {
	var found []Finding
	for _, repository := range report.Repositories {
		for _, finding := range repository.Findings {
			if pathKey(finding.Path) == pathKey(path) {
				found = append(found, finding)
			}
		}
	}
	return found
}

func requireOneFindingAt(t *testing.T, report Report, path string) Finding {
	t.Helper()
	found := findingsAt(report, path)
	require.Len(t, found, 1)
	return found[0]
}

func TestDoctorKeepsWorktreesWhoseFolderIsUnavailable(t *testing.T) {
	for _, test := range []struct {
		name string
		// outside places the worktree beside the base directory, so its own
		// parent folder survives when the base directory goes away.
		outside bool
	}{
		{name: "parent folder missing"},
		{name: "base directory missing", outside: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newMissingFixture(t)
			worktree := f.worktree("topic")
			if test.outside {
				worktree = filepath.Join(f.root, "topic")
			}
			runMaintenanceGit(t, f.repo, "worktree", "add", "--detach", worktree)
			f.stageFile(t, worktree)
			f.entries = []*registry.WorktreeEntry{{
				Path: worktree, Repository: "github.com/acme/widget",
				Generation: projectInspectionGeneration,
			}}
			drive, unplugged := filepath.Join(f.root, "drive"), filepath.Join(f.root, "unplugged")
			require.NoError(t, os.Rename(drive, unplugged))
			away := filepath.Join(f.root, "away")
			if test.outside {
				require.NoError(t, os.Rename(worktree, away))
			}

			report := f.inspect(t)
			found := findingsAt(report, worktree)
			require.Len(t, found, 2)
			for _, finding := range found {
				assert.False(t, finding.Fixable, finding.Code)
			}
			assert.Empty(t, f.fix(t, report))

			require.NoError(t, os.Rename(unplugged, drive))
			if test.outside {
				require.NoError(t, os.Rename(away, worktree))
			}
			assert.Contains(t, gitOutput(t, worktree, "status", "--porcelain"), "A  staged.txt")
		})
	}
}

func TestDoctorPrunesDeletedWorktreesBesideUnavailableOnes(t *testing.T) {
	f := newMissingFixture(t, "deleted")
	unavailable := filepath.Join(f.root, "other-drive", "topic")
	runMaintenanceGit(t, f.repo, "worktree", "add", "-b", "topic", unavailable)
	require.NoError(t, os.RemoveAll(f.worktree("deleted")))
	require.NoError(t, os.RemoveAll(filepath.Dir(unavailable)))

	report := f.inspect(t)
	assert.True(t, requireOneFindingAt(t, report, f.worktree("deleted")).Fixable)
	f.fix(t, report)

	assert.False(t, f.hasRecord(t, "deleted"))
	assert.True(t, f.hasRecord(t, "topic"))

	// The advice for a worktree that is gone for good must lead to a clean report.
	finding := requireOneFindingAt(t, f.inspect(t), unavailable)
	assert.Contains(t, finding.Remediation, quoteArgument(filepath.Dir(unavailable)))
	require.NoError(t, os.Mkdir(filepath.Dir(unavailable), 0o755))
	f.fix(t, f.inspect(t))
	assert.Empty(t, findingsAt(f.inspect(t), unavailable))
}

func TestDoctorPrunesDeletedWorktreesBesideLockedOnes(t *testing.T) {
	f := newMissingFixture(t, "locked", "deleted")
	f.entries = []*registry.WorktreeEntry{{
		Path: f.worktree("locked"), Repository: "github.com/acme/widget",
		Generation: projectInspectionGeneration,
	}}
	runMaintenanceGit(t, f.repo, "worktree", "lock", "--reason", "agent running", f.worktree("locked"))
	require.NoError(t, os.RemoveAll(f.worktree("locked")))
	require.NoError(t, os.RemoveAll(f.worktree("deleted")))

	report := f.inspect(t)
	assert.True(t, requireOneFindingAt(t, report, f.worktree("deleted")).Fixable)
	for _, finding := range findingsAt(report, f.worktree("locked")) {
		assert.False(t, finding.Fixable)
		if finding.Code == MissingWorktreeDirectory {
			assert.Contains(t, finding.Message, "agent running")
			assert.Contains(t, finding.Remediation, "worktree unlock "+quoteArgument(f.worktree("locked")))
		}
	}
	assert.Empty(t, f.fix(t, report))

	assert.False(t, f.hasRecord(t, "deleted"))
	assert.True(t, f.hasRecord(t, "locked"))
}

func TestDoctorNamesTheRepairForARenamedWorktree(t *testing.T) {
	f := newMissingFixture(t, "login", "deleted")
	renamed := f.worktree("login better")
	f.stageFile(t, f.worktree("login"))
	require.NoError(t, os.Rename(f.worktree("login"), renamed))
	require.NoError(t, os.RemoveAll(f.worktree("deleted")))

	report := f.inspect(t)
	assert.Empty(t, findingsAt(report, renamed))
	finding := requireOneFindingAt(t, report, f.worktree("login"))
	assert.False(t, finding.Fixable)
	assert.Contains(t, finding.Remediation, "worktree repair "+quoteArgument(renamed))
	f.fix(t, report)

	assert.False(t, f.hasRecord(t, "deleted"))
	assert.Contains(t, gitOutput(t, renamed, "status", "--porcelain"), "A  staged.txt")
	runMaintenanceGit(t, f.repo, "worktree", "repair", renamed)
	assert.NotContains(t, findingCodes(f.inspect(t)), MissingWorktreeDirectory)
}

// Git's own repair would relink the moved folder to the other worktree's record
// and lose its staged changes and branch, so doctor must not run or suggest it.
func TestDoctorKeepsAWorktreeMovedOntoAnotherRecordedPath(t *testing.T) {
	f := newMissingFixture(t, "topic", "deleted")
	f.stageFile(t, f.worktree("topic"))
	require.NoError(t, os.RemoveAll(f.worktree("deleted")))
	require.NoError(t, os.Rename(f.worktree("topic"), f.worktree("deleted")))

	report := f.inspect(t)
	finding := requireOneFindingAt(t, report, f.worktree("topic"))
	assert.False(t, finding.Fixable)
	assert.NotContains(t, finding.Remediation, "worktree repair")
	f.fix(t, report)

	assert.Contains(t, gitOutput(t, f.worktree("deleted"), "status", "--porcelain"), "A  staged.txt")
	assert.Contains(t, gitOutput(t, f.worktree("deleted"), "branch", "--show-current"), "topic")
}

func TestDoctorAdvisesOnWorktreesOfAMissingRepository(t *testing.T) {
	const placeholder = "--to <new path>"
	t.Run("moved", func(t *testing.T) {
		f := newMissingFixture(t, "topic")
		moved := filepath.Join(f.root, "src", "widget new")
		require.NoError(t, os.Rename(f.repo, moved))
		command := "kwt projects recover " + quoteArgument(f.repo) + " --to "

		report := f.inspect(t)
		for _, path := range []string{f.repo, f.worktree("topic")} {
			assert.Contains(t, requireOneFindingAt(t, report, path).Remediation, command+"<new path>")
		}

		f.currentPath = moved
		report = f.inspect(t)
		for _, path := range []string{f.repo, f.worktree("topic")} {
			finding := requireOneFindingAt(t, report, path)
			assert.False(t, finding.Fixable)
			assert.Contains(t, finding.Remediation, command+quoteArgument(moved))
			assert.NotContains(t, finding.Remediation, "delete")
		}

		// The new location is registered, so its own findings cover the worktree.
		f.registrations = append(f.registrations,
			projectRegistration("github.com/acme/widget", moved, moved))
		report = f.inspect(t)
		finding, _ := requireFindingCode(t, report, BrokenWorktreeBacklink)
		assert.True(t, finding.Fixable)
		for _, finding := range findingsAt(report, f.worktree("topic")) {
			assert.NotEqual(t, ProjectUnreachable, finding.Code)
		}
	})
	t.Run("moved without a registration", func(t *testing.T) {
		f := newMissingFixture(t, "topic")
		moved := filepath.Join(f.root, "src", "moved")
		require.NoError(t, os.Rename(f.repo, moved))
		f.registrations, f.currentPath = nil, moved

		finding := requireOneFindingAt(t, f.inspect(t), f.worktree("topic"))

		assert.Contains(t, finding.Remediation, "git -C "+quoteArgument(moved)+" worktree repair")
		assert.NotContains(t, finding.Remediation, "projects recover")
	})
	t.Run("deleted and cloned again", func(t *testing.T) {
		f := newMissingFixture(t, "topic")
		f.entries = []*registry.WorktreeEntry{{
			Path: f.worktree("topic"), Repository: "github.com/acme/widget",
			Generation: projectInspectionGeneration,
		}}
		require.NoError(t, os.RemoveAll(f.repo))
		f.createRepository(t)
		f.currentPath = f.repo

		report := f.inspect(t)
		finding := requireOneFindingAt(t, report, f.worktree("topic"))

		assert.Equal(t, ProjectUnreachable, finding.Code)
		assert.False(t, finding.Fixable)
		assert.NotContains(t, finding.Remediation, "Restore access")
		assert.NotContains(t, finding.Remediation, placeholder)
		assert.Contains(t, finding.Remediation, "save any files")
		assert.Empty(t, f.fix(t, report))
		assert.DirExists(t, f.worktree("topic"))
	})
}
