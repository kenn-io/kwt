package pr

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/safeguard/safeguardtest"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/pullrequest"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
)

func TestCoreProtectedAttachUsesBlankShellAndCurrentPolicy(t *testing.T) {
	f := cmdtest.StartCore(t)
	t.Setenv("KWT_HOME", t.TempDir())
	cfg := f.Config(t.TempDir())
	cfg.Projects = testPRConfig().Projects
	cfg.Layouts.Default = "dangerous"
	cfg.Layouts.Presets = []models.Layout{{Name: "dangerous", Arrange: "even-horizontal", Panes: []string{"echo forbidden"}}}
	cfg.Fleet.TokenEnv = "CURRENT_PROTECTED_TOKEN"
	withPRCommandDeps(t, cfg, &fakePRService{})
	workspace := pullrequest.Workspace{Path: cfg.Workspaces[0].Path, Branch: "pr-32", Repository: "github.com/acme/widget", SessionName: "kwt-workspace-pr-32", Generation: cmdtest.CoreGeneration}
	project := pullrequest.Project{Identity: "github.com/acme/widget", Path: "/repos/widget"}
	if err := pullrequest.NewFileStore(pullrequest.DefaultStorePath()).Update(t.Context(), func(records map[string]pullrequest.Provenance) error {
		records["pr-32"] = pullrequest.Provenance{Project: project, Workspace: workspace, SourceRepo: project.Identity, SourceBranch: "feature/test"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	safeguardtest.StubGeneration(t, workspace.Path, workspace.Generation)
	inspectPRProjectClone = func(context.Context, pullrequest.Provenance) (pullrequest.Project, []pullrequest.Workspace, error) {
		return project, []pullrequest.Workspace{workspace}, nil
	}
	cmd, _, _ := prTestCommand()
	if err := runPRAttach(cmd, []string{workspace.Path}); err != nil {
		t.Fatal(err)
	}
	terminals := f.Fake.Terminals()
	if len(terminals) != 1 || len(f.Fake.Sent()) != 0 || terminals[0].Keep {
		t.Fatalf("protected flow used a layout or recovery: %+v sent=%q", terminals, f.Fake.Sent())
	}
	if argv := terminals[0].Argv; !slices.Contains(argv, "CURRENT_PROTECTED_TOKEN") || !slices.Contains(argv, "--workspace") {
		t.Fatalf("protected helper omitted current credential policy: %v", argv)
	}
	if got := f.Attached(t); !slices.Equal(got, []string{f.Fake.Socket() + " attach -- " + terminals[0].Address}) {
		t.Fatalf("attach did not use the verified address on the configured socket: %q", got)
	}
}

func requireCorePRWorkspace(t *testing.T, got *pullrequest.Workspace, address string, createdMS int64) {
	t.Helper()
	if got == nil || got.WorkspaceRuntime != models.WorkspaceBackendHerdrCore || got.TmuxSocketName != "" || got.WorkspaceAddress != address || got.WorkspaceCreatedMS != createdMS {
		t.Fatalf("Core PR workspace projection = %+v, want address %q created %d", got, address, createdMS)
	}
}

func setCoreIdentifier(f cmdtest.Core, value string) {
	f.Fake.Update(f.Fake.Terminals()[0].Address, func(t *herdrcore.Terminal) {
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
			t.Setenv("KWT_HOME", t.TempDir())
			f := cmdtest.StartCore(t)
			cfg := f.Config(t.TempDir())
			cfg.Projects = testPRConfig().Projects
			workspace := cmdtest.CorePRWorkspace(cfg)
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
				f.Fake.Stop()
			}
			runs := f.Fake.Calls("terminal.run")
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
			if !tc.offline && f.Fake.Calls("terminal.run") != runs {
				t.Fatal("list started a Core terminal")
			}
		})
	}
}

func TestCorePRImportWithoutStartReportsRuntime(t *testing.T) {
	f := cmdtest.StartCore(t)
	cfg := f.Config(t.TempDir())
	cfg.Projects = testPRConfig().Projects
	workspace := cmdtest.CorePRWorkspace(cfg)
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
	if f.Fake.Calls("terminal.run") != 0 {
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
			t.Setenv("KWT_HOME", t.TempDir())
			f := cmdtest.StartCore(t)
			cfg := f.Config(t.TempDir())
			cfg.Projects = testPRConfig().Projects
			workspace := cmdtest.CorePRWorkspace(cfg)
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
			if f.Fake.Calls("terminal.run") != 1 {
				t.Fatalf("import launched a replacement: runs=%d", f.Fake.Calls("terminal.run"))
			}
		})
	}
}

// After fleet.token_env changes, an existing protected terminal no longer
// meets the credential policy. The structured error must say how to recover.
func TestCorePRImportReportsRecoveryForStaleProtectedTerminal(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	f := cmdtest.StartCore(t)
	cfg := f.Config(t.TempDir())
	cfg.Projects = testPRConfig().Projects
	workspace := cmdtest.CorePRWorkspace(cfg)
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
	stop := herdrcore.NewCore(f.Fake.Socket(), nil).Hint("kill", started.Address)
	if got.SessionStartError == nil || !strings.Contains(got.SessionStartError.Message, stop) || !strings.Contains(got.SessionStartError.Message, "NEW_PR_TOKEN") {
		t.Fatalf("session start error lacks recovery instructions: %+v", got.SessionStartError)
	}
}

// After the guard, the terminal can exit before hc attach starts. A guarded
// client must see that as retryable, an unguarded one as a failed attach.
func TestCorePRAttachClassifiesTerminalExitBeforeLaunch(t *testing.T) {
	for _, guarded := range []bool{true, false} {
		t.Run(map[bool]string{true: "guarded", false: "unguarded"}[guarded], func(t *testing.T) {
			t.Setenv("KWT_HOME", t.TempDir())
			f := cmdtest.StartCore(t)
			cfg := f.Config(t.TempDir())
			endpoint, err := startPRCoreWorkspace(t.Context(), cmdtest.CorePRWorkspace(cfg), cfg)
			if err != nil {
				t.Fatal(err)
			}
			f.Fake.Finish(endpoint.Address)
			cmd, stdout, _ := prTestCommand()
			if err := runPRCoreAttach(cmd, cfg, endpoint, guarded); err == nil {
				t.Fatal("attached to an exited terminal")
			}
			want := `"code": "workspace_creation_failed"`
			if guarded {
				want = `"code": "registration_changed"`
			}
			if !strings.Contains(stdout.String(), want) || len(f.Attached(t)) != 0 {
				t.Fatalf("want %s without launching hc attach, got %s", want, stdout.String())
			}
		})
	}
}

// Once hc attach runs, its exit status is the command's, with no envelope.
func TestCorePRAttachPassesClientExitStatusThrough(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	f := cmdtest.StartCore(t)
	t.Setenv("KWT_TEST_HC_EXIT", "7")
	cfg := f.Config(t.TempDir())
	endpoint, err := startPRCoreWorkspace(t.Context(), cmdtest.CorePRWorkspace(cfg), cfg)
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
