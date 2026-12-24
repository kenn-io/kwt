package maintenance

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// A lost Git record takes the worktree's index and detached HEAD with it. All
// cases share one repository because pruning the deleted worktree must not sweep
// up the others.
func TestDoctorFixPrunesOnlyDeletedWorktrees(t *testing.T) {
	type lostWorktree struct {
		name string
		lose func(path string) error
		kept bool
	}
	for _, repositoryMoved := range []bool{false, true} {
		t.Run(fmt.Sprintf("repository moved %t", repositoryMoved), func(t *testing.T) {
			repo := newMaintenanceTestRepository(t)
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			at := func(name string) string { return filepath.Join(base, "in-"+name, name) }
			record := func(name string) string { return filepath.Join(repo, ".git", "worktrees", name) }
			stage := func(path string) {
				require.NoError(t, os.WriteFile(filepath.Join(path, "staged.txt"), []byte("work\n"), 0o644))
				runMaintenanceGit(t, path, "add", "staged.txt")
			}
			tests := []lostWorktree{
				{name: "deleted", lose: os.RemoveAll},
				{name: "unavailable", kept: true, lose: func(path string) error { return os.RemoveAll(filepath.Dir(path)) }},
				{name: "locked", kept: true, lose: func(path string) error {
					runMaintenanceGit(t, repo, "worktree", "lock", path)
					return os.RemoveAll(path)
				}},
				{name: "staged", kept: true, lose: func(path string) error { stage(path); return os.RemoveAll(path) }},
				{name: "detached", kept: true, lose: func(path string) error {
					runMaintenanceGit(t, path, "checkout", "--detach")
					runMaintenanceGit(t, path, "commit", "--allow-empty", "-m", "work")
					return os.RemoveAll(path)
				}},
				{name: "renamed", kept: true, lose: func(path string) error { stage(path); return os.Rename(path, path+"-better") }},
				{name: "replaced", kept: true, lose: os.RemoveAll},
				{name: "moved", kept: true, lose: func(path string) error { return os.Rename(path, at("replaced")) }},
			}
			var entries []*registry.WorktreeEntry
			for _, test := range tests {
				runMaintenanceGit(t, repo, "worktree", "add", "-b", test.name, at(test.name))
				entries = append(entries, &registry.WorktreeEntry{
					Path: at(test.name), Repository: "github.com/acme/widget", Generation: projectInspectionGeneration,
				})
			}
			for _, test := range tests {
				require.NoError(t, test.lose(at(test.name)), test.name)
			}
			if repositoryMoved {
				moved := filepath.Join(base, "moved-repository")
				require.NoError(t, os.Rename(repo, moved))
				repo = moved
				// Unregistered, the repository is only known from where doctor runs.
				inspector := NewInspector(&models.Config{Worktree: models.WorktreeConfig{BaseDir: filepath.Dir(at("replaced"))}}, nil, nil)
				inspector.CurrentPath = repo
				advice, err := inspector.Inspect(t.Context())
				require.NoError(t, err)
				require.Equal(t, 1, advice.Summary.Findings)
				assert.NotContains(t, fmt.Sprint(advice), "worktree repair")
			}

			report, err := NewInspector(&models.Config{
				Projects: []models.Project{{Name: "widget", Repository: "github.com/acme/widget", Path: repo}},
				Worktree: models.WorktreeConfig{BaseDir: base},
			}, entries, nil).Inspect(t.Context())
			require.NoError(t, err)
			// Git's repair would also relink the moved folder, so no advice may name it.
			assert.NotContains(t, fmt.Sprint(report), "worktree repair")
			var unregistered []string
			require.NoError(t, (&Fixer{
				RegistryEntries: entries,
				Registry: &fakeRegistryMutator{unregister: func(path, _ string) (bool, error) {
					unregistered = append(unregistered, path)
					return true, nil
				}},
			}).Fix(t.Context(), report))

			for _, test := range tests {
				_, err := os.Stat(record(test.name))
				assert.Equal(t, test.kept, err == nil, test.name)
			}
			assert.Equal(t, []string{at("deleted")}, unregistered)
			link, err := shared.ReadWorktreeBacklink(t.Context(), at("replaced"))
			require.NoError(t, err)
			assert.Equal(t, "moved", filepath.Base(link))
		})
	}
}
