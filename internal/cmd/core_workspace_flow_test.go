package cmd

import (
	"context"
	"encoding/json"
	"errors"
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
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/pullrequest"
	dashboard "go.kenn.io/kwt/internal/tui"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

const coreTestGeneration = "0123456789abcdef0123456789abcdef"

type coreCommandFixture struct {
	fake *herdrcore.FakeCore
	bin  string
	// attachLog collects "HC_SOCKET args" for each hc attach.
	attachLog string
}

// startCoreCommandFixture serves a fake Core and puts a stub hc that only
// records attachments first on a PATH without tmux.
func startCoreCommandFixture(t *testing.T) coreCommandFixture {
	t.Helper()
	fake := herdrcore.StartFakeCore(t)
	bin := t.TempDir()
	log := filepath.Join(bin, "attach.log")
	script := "#!/bin/sh\nprintf '%s %s\\n' \"$HC_SOCKET\" \"$*\" >> '" + log + "'\nexit \"${KWT_TEST_HC_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "hc"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return coreCommandFixture{fake: fake, bin: bin, attachLog: log}
}

func (f coreCommandFixture) attached(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.attachLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (f coreCommandFixture) config(root string) *models.Config {
	cfg := &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore, CoreSocket: f.fake.Socket()}}
	cfg.Layouts.Default = "none"
	cfg.Workspaces = []models.Workspace{{Name: "fixture", Path: root}}
	return cfg
}

func TestCoreDirectoryOpenReusesTerminalWithoutTmux(t *testing.T) {
	f := startCoreCommandFixture(t)
	root := t.TempDir()
	cmdtest.InitConfig(t, t.TempDir())
	viper.Set("workspace.backend", models.WorkspaceBackendHerdrCore)
	viper.Set("workspace.core_socket", f.fake.Socket())
	t.Setenv("HC_SOCKET", "/fixture/wrong.sock")
	cfg := f.config(root)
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
	if f.fake.Calls("terminal.run") != 1 || len(endpoints) != 2 || endpoints[0] != endpoints[1] {
		t.Fatalf("directory reopen duplicated workspace: runs=%d endpoints=%+v", f.fake.Calls("terminal.run"), endpoints)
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
	f := startCoreCommandFixture(t)
	cfg := f.config(t.TempDir())
	backend := newTUIBackend(cfg)
	cfg.Layouts.Presets = []models.Layout{{Name: "two", Arrange: "even-horizontal", Panes: []string{"echo one", "echo two"}}}
	row := workspaceRows(cfg.Workspaces, []workspaceRuntime.Session{{}})[0]
	if _, err := backend.OpenResident(t.Context(), row, "two"); err == nil || !strings.Contains(err.Error(), "multi-pane layouts require tmux") {
		t.Fatalf("unsupported Core geometry accepted: %v", err)
	}
	if f.fake.Calls("terminal.run") != 0 {
		t.Fatal("unsupported layout reached Core")
	}
}

func TestCoreProtectedAttachUsesBlankShellAndCurrentPolicy(t *testing.T) {
	f := startCoreCommandFixture(t)
	t.Setenv("KWT_HOME", t.TempDir())
	cfg := f.config(t.TempDir())
	cfg.Projects = testPRConfig().Projects
	cfg.Layouts.Default = "dangerous"
	cfg.Layouts.Presets = []models.Layout{{Name: "dangerous", Arrange: "even-horizontal", Panes: []string{"echo forbidden"}}}
	cfg.Fleet.TokenEnv = "CURRENT_PROTECTED_TOKEN"
	withPRCommandDeps(t, cfg, &fakePRService{})
	workspace := pullrequest.Workspace{Path: cfg.Workspaces[0].Path, Branch: "pr-32", Repository: "github.com/acme/widget", SessionName: "kwt-workspace-pr-32", Generation: coreTestGeneration}
	project := pullrequest.Project{Identity: "github.com/acme/widget", Path: "/repos/widget"}
	if err := pullrequest.NewFileStore(prStorePath()).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["pr-32"] = pullrequest.Provenance{Project: project, Workspace: workspace, SourceRepo: project.Identity, SourceBranch: "feature/test"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stubPRWorkspaceGeneration(t, workspace.Path, workspace.Generation)
	inspectPRProjectClone = func(context.Context, pullrequest.Provenance) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	cmd, _, _ := prTestCommand()
	if err := runPRAttach(cmd, []string{workspace.Path}); err != nil {
		t.Fatal(err)
	}
	terminals := f.fake.Terminals()
	if len(terminals) != 1 || len(f.fake.Sent()) != 0 || terminals[0].Keep {
		t.Fatalf("protected flow used a layout or recovery: %+v sent=%q", terminals, f.fake.Sent())
	}
	if argv := terminals[0].Argv; !slices.Contains(argv, "CURRENT_PROTECTED_TOKEN") || !slices.Contains(argv, "--workspace") {
		t.Fatalf("protected helper omitted current credential policy: %v", argv)
	}
	if got := f.attached(t); !slices.Equal(got, []string{f.fake.Socket() + " attach -- " + terminals[0].Address}) {
		t.Fatalf("attach did not use the verified address on the configured socket: %q", got)
	}
}

func TestCoreEndpointSurvivesPublicProjections(t *testing.T) {
	entry := kwt.Entry{Path: "/fixture/repo", Generation: coreTestGeneration, SessionName: "repo-main", SessionLive: true,
		WorkspaceRuntime: models.WorkspaceBackendHerdrCore, WorkspaceAddress: "t91", WorkspaceCreatedMS: 123, TmuxAttachMode: models.TmuxAttachNone}
	listed := listedWorktree(entry)
	if listed.WorkspaceRuntime != models.WorkspaceBackendHerdrCore || listed.WorkspaceAddress != "t91" || listed.WorkspaceCreatedMS != 123 || listed.TmuxAttachMode != models.TmuxAttachNone {
		t.Fatalf("public worktree projection lost Core endpoint: %+v", listed)
	}
	endpoint := dashboardInventoryEntry(entry, "/fixture/core.sock").Endpoint
	if !endpoint.IsCore() || endpoint.Address != "t91" || endpoint.CreatedMS != 123 || endpoint.WorkspaceGeneration != coreTestGeneration {
		t.Fatalf("dashboard lost Core endpoint: %+v", endpoint)
	}
}

// Rows the dashboard builds from the daemon's inventory must still reach the
// configured Core when the user stops the workspace.
func TestCoreDashboardStopsWorktreeFromDaemonInventory(t *testing.T) {
	f := startCoreCommandFixture(t)
	cmdtest.InitConfig(t, t.TempDir())
	path := t.TempDir()
	cfg := f.config(t.TempDir())
	started, err := newConfiguredWorkspaceSessions(cfg, nil, nil).EstablishWithGeneration(t.Context(), "repo-main", path, coreTestGeneration, models.Layout{})
	if err != nil {
		t.Fatal(err)
	}
	inventory := kwt.Entry{Path: path, Generation: coreTestGeneration, SessionName: started.SessionName, SessionLive: true,
		WorkspaceRuntime: models.WorkspaceBackendHerdrCore, WorkspaceAddress: started.Address, WorkspaceCreatedMS: started.CreatedMS, TmuxAttachMode: models.TmuxAttachNone}
	entry := dashboardInventoryEntry(inventory, inventoryCoreSocket(kwt.Snapshot{Config: cfg}))
	row := buildTUIRow(entry, &models.WorktreeStatus{}, workspaceRuntime.Session{Endpoint: entry.Endpoint, Live: true})
	if err := newTUIBackend(cfg).KillSession(row); err != nil {
		t.Fatalf("stop through a daemon inventory row: %v", err)
	}
	if f.fake.Calls("terminal.kill") != 1 {
		t.Fatal("the Core workspace was not stopped")
	}
}

func TestCoreAddPreflightUsesSelectedRuntimeAndRejectsGeometry(t *testing.T) {
	repository := cmdtest.NewRepo(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	f := startCoreCommandFixture(t)
	if err := os.Symlink(realGit, filepath.Join(f.bin, "git")); err != nil {
		t.Fatal(err)
	}
	cfg := f.config(repository)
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
	if f.fake.Calls("terminal.run") != 0 {
		t.Fatal("preflight reached Core")
	}
}

func TestCoreDashboardPreparesResidentAttachBeforeStartingChild(t *testing.T) {
	f := startCoreCommandFixture(t)
	cmdtest.InitConfig(t, t.TempDir())
	t.Setenv("TMUX", "")
	cfg := f.config(t.TempDir())
	backend := newTUIBackend(cfg)
	row := workspaceRows(cfg.Workspaces, []workspaceRuntime.Session{{}})[0]
	if !backend.AttachesResident() {
		t.Fatal("Core dashboard does not choose resident child attachment")
	}
	process, err := backend.OpenResident(t.Context(), row, "none")
	if err != nil {
		t.Fatal(err)
	}
	address := f.fake.Terminals()[0].Address
	if process == nil || process.Process != nil || !slices.Equal(process.Args[1:], []string{"attach", "--", address}) {
		t.Fatalf("attach was not prepared as a child: %+v", process)
	}
	if len(f.attached(t)) != 0 {
		t.Fatal("attachment started before the dashboard suspended")
	}
	if err := process.Run(); err != nil {
		t.Fatal(err)
	}
	if got := f.attached(t); len(got) != 1 || !strings.HasSuffix(got[0], address) {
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

func corePRWorkspace(cfg *models.Config) pullrequest.Workspace {
	return pullrequest.Workspace{Path: cfg.Workspaces[0].Path, Branch: "pr-32", SessionName: "kwt-workspace-pr-32", Generation: coreTestGeneration, TmuxSocketName: "kwt-pr-stale", TmuxAttachMode: models.TmuxAttachProtected}
}

func requireCorePRWorkspace(t *testing.T, got *pullrequest.Workspace, address string, createdMS int64) {
	t.Helper()
	if got == nil || got.WorkspaceRuntime != models.WorkspaceBackendHerdrCore || got.TmuxSocketName != "" || got.WorkspaceAddress != address || got.WorkspaceCreatedMS != createdMS {
		t.Fatalf("Core PR workspace projection = %+v, want address %q created %d", got, address, createdMS)
	}
}

func setCoreIdentifier(f coreCommandFixture, value string) {
	f.fake.Update(f.fake.Terminals()[0].Address, func(t *herdrcore.Terminal) {
		if value == "" {
			delete(t.Labels, "kwt.identifier")
		} else {
			t.Labels["kwt.identifier"] = value
		}
	})
}

// PR list reports a Core address only for the verified live terminal of the
// imported session, and never starts one.
func TestCorePRListReportsRuntimeAndLiveAddress(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start      bool
		offline    bool
		identifier string
		published  bool
	}{
		{name: "absent terminal"},
		{name: "established terminal", start: true, published: true},
		{name: "offline", offline: true},
		{name: "altered identifier", start: true, identifier: "kwt-workspace-other"},
		{name: "missing identifier", start: true, identifier: "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startCoreCommandFixture(t)
			cfg := f.config(t.TempDir())
			cfg.Projects = testPRConfig().Projects
			workspace := corePRWorkspace(cfg)
			var started workspaceRuntime.Endpoint
			if tc.start {
				var err error
				if started, err = startPRCoreWorkspace(t.Context(), workspace, cfg); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.identifier {
			case "":
			case "-":
				setCoreIdentifier(f, "")
			default:
				setCoreIdentifier(f, tc.identifier)
			}
			if tc.offline {
				f.fake.Stop()
			}
			runs := f.fake.Calls("terminal.run")
			source := pullrequest.Branch{Repository: pullrequest.Repository{Identity: "github.com/octocat/widget"}}
			withPRCommandDeps(t, cfg, &fakePRService{prs: []pullrequest.PullRequest{{Number: 32, Source: source, Workspace: &workspace}, {Number: 33, Source: source}}})
			cmd, stdout, _ := prTestCommand()
			if err := runPRList(cmd, nil); err != nil {
				t.Fatal(err)
			}
			var got struct {
				PullRequests []pullrequest.PullRequest `json:"pull_requests"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if len(got.PullRequests) != 2 || got.PullRequests[1].Workspace != nil {
				t.Fatalf("list changed workspace presence: %s", stdout.String())
			}
			address, created := "", int64(0)
			if tc.published {
				address, created = started.Address, started.CreatedMS
			}
			requireCorePRWorkspace(t, got.PullRequests[0].Workspace, address, created)
			if !tc.offline && f.fake.Calls("terminal.run") != runs {
				t.Fatal("list started a Core terminal")
			}
		})
	}
}

func TestCorePRImportWithoutStartReportsRuntime(t *testing.T) {
	f := startCoreCommandFixture(t)
	cfg := f.config(t.TempDir())
	cfg.Projects = testPRConfig().Projects
	workspace := corePRWorkspace(cfg)
	withPRCommandDeps(t, cfg, &fakePRService{result: pullrequest.ImportResult{Status: pullrequest.ImportCreated, Workspace: workspace}})
	prStartSession = false
	cmd, stdout, _ := prTestCommand()
	if err := runPRImport(cmd, []string{"32"}); err != nil {
		t.Fatal(err)
	}
	var got pullrequest.ImportResult
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	requireCorePRWorkspace(t, &got.Workspace, "", 0)
	requireCorePRWorkspace(t, got.PullRequest.Workspace, "", 0)
	if f.fake.Calls("terminal.run") != 0 {
		t.Fatal("import without --start-session started Core")
	}
}

func TestCorePRImportStartSessionPublishesOnlyVerifiedLiveIdentifier(t *testing.T) {
	for _, tc := range []struct {
		name, identifier string
		published        bool
	}{
		{"matching", "kwt-workspace-pr-32", true},
		{"mismatched", "kwt-workspace-other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startCoreCommandFixture(t)
			cfg := f.config(t.TempDir())
			cfg.Projects = testPRConfig().Projects
			workspace := corePRWorkspace(cfg)
			started, err := startPRCoreWorkspace(t.Context(), workspace, cfg)
			if err != nil {
				t.Fatal(err)
			}
			setCoreIdentifier(f, tc.identifier)
			withPRCommandDeps(t, cfg, &fakePRService{result: pullrequest.ImportResult{Status: pullrequest.ImportExisting, Workspace: workspace}})
			prStartSession = true
			withPRWorkspaceGeneration = func(_ context.Context, _, _, _ string, fn func() error) error { return fn() }
			cmd, stdout, _ := prTestCommand()
			if err := runPRImport(cmd, []string{"32"}); err != nil {
				t.Fatal(err)
			}
			var got pullrequest.ImportResult
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if tc.published {
				requireCorePRWorkspace(t, &got.Workspace, started.Address, started.CreatedMS)
				if got.SessionStartError != nil {
					t.Fatalf("verified live terminal reported %+v", got.SessionStartError)
				}
			} else {
				requireCorePRWorkspace(t, &got.Workspace, "", 0)
				requireCorePRWorkspace(t, got.PullRequest.Workspace, "", 0)
				if got.SessionStartError == nil {
					t.Fatal("unverified live terminal was not reported as a session start failure")
				}
			}
			if f.fake.Calls("terminal.run") != 1 {
				t.Fatalf("import launched a replacement: runs=%d", f.fake.Calls("terminal.run"))
			}
		})
	}
}

// After fleet.token_env changes, an existing protected terminal no longer
// meets the credential policy. The structured error must say how to recover.
func TestCorePRImportReportsRecoveryForStaleProtectedTerminal(t *testing.T) {
	f := startCoreCommandFixture(t)
	cfg := f.config(t.TempDir())
	cfg.Projects = testPRConfig().Projects
	workspace := corePRWorkspace(cfg)
	started, err := startPRCoreWorkspace(t.Context(), workspace, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Fleet.TokenEnv = "NEW_PR_TOKEN"
	withPRCommandDeps(t, cfg, &fakePRService{result: pullrequest.ImportResult{Status: pullrequest.ImportExisting, Workspace: workspace}})
	prStartSession = true
	withPRWorkspaceGeneration = func(_ context.Context, _, _, _ string, fn func() error) error { return fn() }
	cmd, stdout, _ := prTestCommand()
	if err := runPRImport(cmd, []string{"32"}); err != nil {
		t.Fatal(err)
	}
	var got pullrequest.ImportResult
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	stop := herdrcore.NewCore(f.fake.Socket(), nil).Hint("kill", started.Address)
	if got.SessionStartError == nil || !strings.Contains(got.SessionStartError.Message, stop) || !strings.Contains(got.SessionStartError.Message, "NEW_PR_TOKEN") {
		t.Fatalf("session start error lacks recovery instructions: %+v", got.SessionStartError)
	}
}

// After the guard, the terminal can exit before hc attach starts. A guarded
// client must see that as retryable, an unguarded one as a failed attach.
func TestCorePRAttachClassifiesTerminalExitBeforeLaunch(t *testing.T) {
	for _, guarded := range []bool{true, false} {
		t.Run(map[bool]string{true: "guarded", false: "unguarded"}[guarded], func(t *testing.T) {
			f := startCoreCommandFixture(t)
			cfg := f.config(t.TempDir())
			endpoint, err := startPRCoreWorkspace(t.Context(), corePRWorkspace(cfg), cfg)
			if err != nil {
				t.Fatal(err)
			}
			f.fake.Finish(endpoint.Address)
			cmd, stdout, _ := prTestCommand()
			if err := runPRCoreAttach(cmd, cfg, endpoint, guarded); err == nil {
				t.Fatal("attached to an exited terminal")
			}
			want := `"code": "workspace_creation_failed"`
			if guarded {
				want = `"code": "registration_changed"`
			}
			if !strings.Contains(stdout.String(), want) || len(f.attached(t)) != 0 {
				t.Fatalf("want %s without launching hc attach, got %s", want, stdout.String())
			}
		})
	}
}

// Once hc attach runs, its exit status is the command's, with no envelope.
func TestCorePRAttachPassesClientExitStatusThrough(t *testing.T) {
	f := startCoreCommandFixture(t)
	t.Setenv("KWT_TEST_HC_EXIT", "7")
	cfg := f.config(t.TempDir())
	endpoint, err := startPRCoreWorkspace(t.Context(), corePRWorkspace(cfg), cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd, stdout, _ := prTestCommand()
	err = runPRCoreAttach(cmd, cfg, endpoint, true)
	exited, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exited.ExitCode() != 7 || stdout.Len() != 0 {
		t.Fatalf("client status was wrapped: %v stdout=%q", err, stdout.String())
	}
}
