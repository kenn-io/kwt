package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
)

func TestCoreEndpointSurvivesPublicProjections(t *testing.T) {
	entry := kwt.Entry{Path: "/fixture/repo", Generation: cmdtest.CoreGeneration, SessionName: "repo-main", SessionLive: true,
		WorkspaceRuntime: models.WorkspaceBackendHerdrCore, WorkspaceAddress: "t91", WorkspaceCreatedMS: 123, TmuxAttachMode: models.TmuxAttachNone}
	listed := listedWorktree(entry)
	if listed.WorkspaceRuntime != models.WorkspaceBackendHerdrCore || listed.WorkspaceAddress != "t91" || listed.WorkspaceCreatedMS != 123 || listed.TmuxAttachMode != models.TmuxAttachNone {
		t.Fatalf("public worktree projection lost Core endpoint: %+v", listed)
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
