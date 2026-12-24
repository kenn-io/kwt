package cmd

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/git"
	dashboard "go.kenn.io/kwt/internal/tui"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

func TestCoreDirectoryOpenReusesTerminalWithoutTmux(t *testing.T) {
	f := cmdtest.StartCore(t)
	root := t.TempDir()
	cmdtest.InitConfig(t, t.TempDir())
	viper.Set("workspace.backend", models.WorkspaceBackendHerdrCore)
	viper.Set("workspace.core_socket", f.Fake.Socket())
	t.Setenv("HC_SOCKET", "/fixture/wrong.sock")
	cfg := f.Config(root)
	originalLayout, originalSelect := openLayout, openSelectLayout
	openLayout, openSelectLayout = "none", false
	t.Cleanup(func() { openLayout, openSelectLayout = originalLayout, originalSelect })
	var endpoints []workspaceRuntime.Endpoint
	for range 2 {
		err := openSelectedDirectoryWorkspaceWithResult(t.Context(), &cli.CommandContext{Config: cfg}, cfg.Workspaces[0], nil, true, false, func(endpoint workspaceRuntime.Endpoint) error {
			endpoints = append(endpoints, endpoint)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if f.Fake.Calls("terminal.run") != 1 || len(endpoints) != 2 || endpoints[0] != endpoints[1] {
		t.Fatalf("directory reopen duplicated workspace: runs=%d endpoints=%+v", f.Fake.Calls("terminal.run"), endpoints)
	}
	wire, err := json.Marshal(openSessionResultFromEndpoint(endpoints[0]))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(wire, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["workspace_runtime"] != models.WorkspaceBackendHerdrCore || fields["workspace_address"] != endpoints[0].Address || fields["tmux_socket_name"] != nil || fields["tmux_attach_mode"] != string(models.TmuxAttachNone) {
		t.Fatalf("Core endpoint was lost or reported as tmux: %s", wire)
	}
}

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

func TestCoreEndpointSurvivesPublicProjections(t *testing.T) {
	entry := kwt.Entry{Path: "/fixture/repo", Generation: cmdtest.CoreGeneration, SessionName: "repo-main", SessionLive: true,
		WorkspaceRuntime: models.WorkspaceBackendHerdrCore, WorkspaceAddress: "t91", WorkspaceCreatedMS: 123, TmuxAttachMode: models.TmuxAttachNone}
	listed := listedWorktree(entry)
	if listed.WorkspaceRuntime != models.WorkspaceBackendHerdrCore || listed.WorkspaceAddress != "t91" || listed.WorkspaceCreatedMS != 123 || listed.TmuxAttachMode != models.TmuxAttachNone {
		t.Fatalf("public worktree projection lost Core endpoint: %+v", listed)
	}
	endpoint := dashboardInventoryEntry(entry, "/fixture/core.sock").Endpoint
	if !endpoint.IsCore() || endpoint.Address != "t91" || endpoint.CreatedMS != 123 || endpoint.WorkspaceGeneration != cmdtest.CoreGeneration {
		t.Fatalf("dashboard lost Core endpoint: %+v", endpoint)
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

func TestCoreAddPreflightUsesSelectedRuntimeAndRejectsGeometry(t *testing.T) {
	repository := cmdtest.NewRepo(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	f := cmdtest.StartCore(t)
	if err := os.Symlink(realGit, filepath.Join(f.Bin, "git")); err != nil {
		t.Fatal(err)
	}
	cfg := f.Config(repository)
	oldLayout, oldSelect := addLayout, addSelectLayout
	addLayout, addSelectLayout = "none", false
	t.Cleanup(func() { addLayout, addSelectLayout = oldLayout, oldSelect })
	ctx := &cli.CommandContext{Config: cfg, Git: git.New(repository)}
	if _, _, err := prepareLaunch(ctx); err != nil {
		t.Fatalf("selected Core still requires tmux: %v", err)
	}
	cfg.Layouts.Presets = []models.Layout{{Name: "two", Arrange: "even-horizontal", Panes: []string{"echo one", "echo two"}}}
	addLayout = "two"
	if _, _, err := prepareLaunch(ctx); err == nil || !strings.Contains(err.Error(), "multi-pane layouts require tmux") {
		t.Fatalf("add did not reject unsupported geometry before mutation: %v", err)
	}
	if f.Fake.Calls("terminal.run") != 0 {
		t.Fatal("preflight reached Core")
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
	_, err := resolveExistingWorkspaceEndpoint(t.Context(), row, func(context.Context, workspaceRuntime.Request) (workspaceRuntime.Endpoint, error) {
		return replacement, nil
	})
	if err == nil {
		t.Fatal("cached attach switched to a replacement workspace")
	}
}
