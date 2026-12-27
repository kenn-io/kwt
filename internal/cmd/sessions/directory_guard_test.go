package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

func TestCoreDirectoryOpenWaitsForRepositoryMutation(t *testing.T) {
	cmdtest.IsolateHome(t)
	path := cmdtest.NewRepo(t)
	cmdtest.EnsureGeneration(t, path, path)
	cfg := &models.Config{}
	cfg.Workspace.Backend = models.WorkspaceBackendHerdrCore
	cfg.Workspace.CoreSocket = filepath.Join(t.TempDir(), "missing.sock")
	originalLayout := openLayout
	openLayout = tmux.BlankLayoutName
	t.Cleanup(func() { openLayout = originalLayout })
	lock := flock.New(filepath.Join(path, ".git", "kwt-worktree.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Unlock()) })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := openSelectedDirectoryWorkspace(ctx, &cli.CommandContext{Config: cfg}, models.Workspace{Name: "notes", Path: path}, nil, true, false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestCoreDirectoryEstablishmentRejectsMissingRemovedOrChangedCheckout(t *testing.T) {
	for _, name := range []string{"missing", "removed before guard", "changed checkout"} {
		t.Run(name, func(t *testing.T) {
			cmdtest.IsolateHome(t)
			var path string
			var beforeGuard func()
			switch name {
			case "changed checkout":
				path = cmdtest.NewRepo(t)
				cmdtest.EnsureGeneration(t, path, path)
				beforeGuard = func() {
					require.NoError(t, os.WriteFile(filepath.Join(path, ".git", "kwt-generation"), []byte("ffffffffffffffffffffffffffffffff\n"), 0600))
				}
			default:
				_, checkout := cmdtest.NewLinkedCheckout(t)
				path = filepath.Join(checkout, "subdir")
				if name == "removed before guard" {
					require.NoError(t, os.Mkdir(path, 0755))
					beforeGuard = func() { require.NoError(t, os.Remove(path)) }
				}
			}
			cfg := &models.Config{}
			cfg.Workspace.Backend = models.WorkspaceBackendHerdrCore
			if beforeGuard != nil {
				originalHook := safeguard.BeforeAcquire
				t.Cleanup(func() { safeguard.BeforeAcquire = originalHook })
				safeguard.BeforeAcquire = beforeGuard
			}
			called := false
			err := safeguard.EstablishDirectorySession(t.Context(), cfg, path, func(string) error { called = true; return nil })
			require.Error(t, err)
			require.False(t, called)
		})
	}
}
