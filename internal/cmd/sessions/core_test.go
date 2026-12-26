package sessions

import (
	"encoding/json"
	"testing"

	"github.com/spf13/viper"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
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
