package checkout

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
)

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
