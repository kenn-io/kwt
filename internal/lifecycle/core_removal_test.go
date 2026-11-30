package lifecycle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type coreRemovalFixture struct {
	fake       *herdrcore.FakeCore
	core       *herdrcore.Core
	home       string
	repository string
	path       string
	generation string
}

func newCoreRemovalFixture(t *testing.T, branch string) coreRemovalFixture {
	t.Helper()
	fake := herdrcore.StartFakeCore(t)
	repository, path := removalRepository(t, branch)
	generation, err := openSharedWorktrees(t, git.New(repository)).EnsureIdentity(t.Context(), path, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[workspace]\ncore_socket="+strconv.Quote(fake.Socket())+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return coreRemovalFixture{fake: fake, core: herdrcore.NewCore(fake.Socket(), nil), home: home, repository: repository, path: path, generation: generation}
}

// establish launches a workspace in an existing directory, as Core requires.
func (f coreRemovalFixture) establish(t *testing.T, w herdrcore.Workspace) *herdrcore.Terminal {
	t.Helper()
	if err := os.MkdirAll(w.Directory, 0o755); err != nil {
		t.Fatal(err)
	}
	terminal, err := f.core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	return terminal
}

func (f coreRemovalFixture) remove(t *testing.T, force bool) (RemovalResult, error) {
	t.Helper()
	return newFixtureRemovalService(RemovalServiceOptions{Home: f.home}).Remove(t.Context(), RemovalRequest{RepositoryPath: f.repository, Path: f.path, ExpectedGeneration: f.generation, Force: force})
}

// Direct and force removals must not delete a checkout a live Core
// workspace still runs in, including directory workspaces inside it.
func TestRemovalRefusesLiveCoreWorkspace(t *testing.T) {
	for _, scenario := range []string{"checkout", "checkout with force", "descendant", "symlinked descendant", "pending descendant", "moved checkout"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCoreRemovalFixture(t, "core-live")
			var terminal *herdrcore.Terminal
			switch scenario {
			case "checkout", "checkout with force":
				terminal = f.establish(t, herdrcore.Workspace{Directory: f.path, Generation: f.generation, Identifier: "kwt-wt"})
			case "descendant", "pending descendant":
				terminal = f.establish(t, herdrcore.Workspace{Directory: filepath.Join(f.path, "notes"), Identifier: "notes"})
				if scenario == "pending descendant" {
					f.fake.Update(terminal.Address, func(t *herdrcore.Terminal) { t.State, t.Reason = "finished", "spawn_pending" })
				}
			case "symlinked descendant":
				alias := filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(f.path, alias); err != nil {
					t.Skip("symlinks unavailable")
				}
				terminal = f.establish(t, herdrcore.Workspace{Directory: filepath.Join(alias, "notes"), Identifier: "notes"})
			case "moved checkout":
				terminal = f.establish(t, herdrcore.Workspace{Directory: filepath.Join(f.path, "notes"), ContainingGeneration: f.generation, Identifier: "notes"})
				moved := f.path + "-moved"
				if output, err := exec.CommandContext(t.Context(), "git", "-C", f.repository, "worktree", "move", f.path, moved).CombinedOutput(); err != nil {
					t.Fatalf("move: %s: %v", output, err)
				}
				f.path = moved
			}
			result, err := f.remove(t, strings.HasSuffix(scenario, "force"))
			if !service.IsCode(err, service.ProtectedSessionLive) || result.WorktreeRemoved {
				t.Fatalf("removed under a live Core workspace: %+v %v", result, err)
			}
			if !strings.Contains(err.Error(), f.core.Hint("kill", terminal.Address)) {
				t.Fatalf("refusal lacks the configured stop command: %v", err)
			}
			if _, err := os.Stat(f.path); err != nil {
				t.Fatalf("refusal lost the checkout: %v", err)
			}
		})
	}
}

// An unreachable configured Core is no proof that no workspace survives,
// even after switching back to tmux.
func TestRemovalWithUnreachableConfiguredCoreFailsClosed(t *testing.T) {
	f := newCoreRemovalFixture(t, "core-unknown")
	f.fake.Stop()
	result, err := f.remove(t, true)
	if !service.IsCode(err, service.ProtectedEndpointInventoryIncomplete) || result.WorktreeRemoved {
		t.Fatalf("removed without Core state: %+v %v", result, err)
	}
	if _, err := os.Stat(f.path); err != nil {
		t.Fatalf("refusal lost the checkout: %v", err)
	}
}

// Finished records never block removal, whatever helper or credential policy
// launched them. Removal cleans the checkout's own records and keeps the
// history of directory workspaces and other checkouts.
func TestRemovalCleansOnlyTheCheckoutsFinishedRecords(t *testing.T) {
	f := newCoreRemovalFixture(t, "core-finished")
	own := f.establish(t, herdrcore.Workspace{Directory: f.path, Generation: f.generation, Identifier: "kwt-wt"})
	f.fake.Update(own.Address, func(t *herdrcore.Terminal) { t.Argv = []string{"/old/release/kwt", "herdr", "_run-command"} })
	directory := f.establish(t, herdrcore.Workspace{Directory: filepath.Join(f.path, "notes"), Identifier: "notes"})
	other := f.establish(t, herdrcore.Workspace{Directory: filepath.Join(t.TempDir(), "other"), Generation: "fedcba9876543210fedcba9876543210", Identifier: "other"})
	for _, terminal := range []*herdrcore.Terminal{own, directory, other} {
		f.fake.Finish(terminal.Address)
	}
	result, err := f.remove(t, false)
	if err != nil || !result.WorktreeRemoved {
		t.Fatalf("removal: %+v %v", result, err)
	}
	var left []string
	for _, terminal := range f.fake.Terminals() {
		left = append(left, terminal.Address)
	}
	if strings.Join(left, ",") != directory.Address+","+other.Address {
		t.Fatalf("records after removal: %v (own %s, directory %s, other %s)", left, own.Address, directory.Address, other.Address)
	}
}

func TestRemovalIgnoresStandaloneTerminals(t *testing.T) {
	f := newCoreRemovalFixture(t, "core-standalone")
	f.fake.Add(herdrcore.Terminal{Directory: f.path, Labels: map[string]string{"kwt.managed": "true", "kwt.context": "run"}})
	if result, err := f.remove(t, false); err != nil || !result.WorktreeRemoved {
		t.Fatalf("standalone terminal blocked removal: %+v %v", result, err)
	}
}
