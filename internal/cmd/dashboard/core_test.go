package dashboard

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	dashboard "go.kenn.io/kwt/internal/tui"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

func TestCoreMultipaneLayoutRejectedBeforeLaunch(t *testing.T) {
	cmdtest.IsolateHome(t)
	f := cmdtest.StartCore(t)
	cfg := f.Config(t.TempDir())
	backend := newTUIBackend(cfg)
	cfg.Layouts.Presets = []models.Layout{{Name: "two", Arrange: "even-horizontal", Panes: []string{"echo one", "echo two"}}}
	row := workspaceRows(cfg.Workspaces, []workspaceRuntime.Session{{}})[0]
	if _, err := backend.OpenResident(t.Context(), row, "two"); err == nil || !strings.Contains(err.Error(), "multi-pane layouts require tmux") {
		t.Fatalf("unsupported Core geometry accepted: %v", err)
	}
	if f.Fake.Calls("terminal.run") != 0 {
		t.Fatal("unsupported layout reached Core")
	}
}

// Rows the dashboard builds from the daemon's inventory must still reach the
// configured Core when the user stops the workspace.
func TestCoreDashboardStopsWorktreeFromDaemonInventory(t *testing.T) {
	f := cmdtest.StartCore(t)
	cmdtest.InitConfig(t, t.TempDir())
	path := t.TempDir()
	cfg := f.Config(t.TempDir())
	started, err := workspaceRuntime.NewConfigured(cfg, nil, nil).EstablishWithGeneration(t.Context(), "repo-main", path, cmdtest.CoreGeneration, models.Layout{})
	if err != nil {
		t.Fatal(err)
	}
	inventory := kwt.Entry{Path: path, Generation: cmdtest.CoreGeneration, SessionName: started.SessionName, SessionLive: true,
		WorkspaceRuntime: models.WorkspaceBackendHerdrCore, WorkspaceAddress: started.Address, WorkspaceCreatedMS: started.CreatedMS, TmuxAttachMode: models.TmuxAttachNone}
	entry := dashboardInventoryEntry(inventory, inventoryCoreSocket(kwt.Snapshot{Config: cfg}))
	row := buildTUIRow(entry, &models.WorktreeStatus{}, workspaceRuntime.Session{Endpoint: entry.Endpoint, Live: true})
	if err := newTUIBackend(cfg).KillSession(row); err != nil {
		t.Fatalf("stop through a daemon inventory row: %v", err)
	}
	if f.Fake.Calls("terminal.kill") != 1 {
		t.Fatal("the Core workspace was not stopped")
	}
}

func TestCoreDashboardPreparesResidentAttachBeforeStartingChild(t *testing.T) {
	f := cmdtest.StartCore(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Setenv("TMUX", "")
	cfg := f.Config(t.TempDir())
	backend := newTUIBackend(cfg)
	row := workspaceRows(cfg.Workspaces, []workspaceRuntime.Session{{}})[0]
	if !backend.AttachesResident() {
		t.Fatal("Core dashboard does not choose resident child attachment")
	}
	process, err := backend.OpenResident(t.Context(), row, "none")
	if err != nil {
		t.Fatal(err)
	}
	address := f.Fake.Terminals()[0].Address
	if process == nil || process.Process != nil || !slices.Equal(process.Args[1:], []string{"attach", "--", address}) {
		t.Fatalf("attach was not prepared as a child: %+v", process)
	}
	if len(f.Attached(t)) != 0 {
		t.Fatal("attachment started before the dashboard suspended")
	}
	if err := process.Run(); err != nil {
		t.Fatal(err)
	}
	if got := f.Attached(t); len(got) != 1 || !strings.HasSuffix(got[0], address) {
		t.Fatalf("prepared attach did not use the verified address: %q", got)
	}
}

func TestCoreCachedAttachRefusesReplacementAddress(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	cached := workspaceRuntime.Endpoint{SessionName: "fixture", Runtime: models.WorkspaceBackendHerdrCore, Address: "t91", CreatedMS: 123}
	replacement := workspaceRuntime.Endpoint{SessionName: "fixture", Runtime: models.WorkspaceBackendHerdrCore, Address: "t92", CreatedMS: 124}
	row := dashboard.Row{Workspace: &dashboard.WorkspaceInfo{Name: "fixture", Path: t.TempDir()}, SessionName: "fixture", SessionLive: true, Endpoint: cached}
	_, err := resolveExistingWorkspaceEndpoint(t.Context(), row, nil, io.Discard, func(context.Context, workspaceRuntime.Request) (workspaceRuntime.Endpoint, error) {
		return replacement, nil
	})
	if err == nil {
		t.Fatal("cached attach switched to a replacement workspace")
	}
}
