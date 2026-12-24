package cmdtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/pkg/models"
)

const CoreGeneration = "0123456789abcdef0123456789abcdef"

type Core struct {
	Fake *herdrcore.FakeCore
	Bin  string
	// attachLog collects "HC_SOCKET args" for each hc attach.
	attachLog string
}

// StartCore serves a fake Core and puts a stub hc that only
// records attachments first on a PATH without tmux.
func StartCore(t *testing.T) Core {
	t.Helper()
	fake := herdrcore.StartFakeCore(t)
	bin := t.TempDir()
	log := filepath.Join(bin, "attach.log")
	script := "#!/bin/sh\nprintf '%s %s\\n' \"$HC_SOCKET\" \"$*\" >> '" + log + "'\nexit \"${KWT_TEST_HC_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "hc"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return Core{Fake: fake, Bin: bin, attachLog: log}
}

func (f Core) Attached(t *testing.T) []string {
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

func (f Core) Config(root string) *models.Config {
	cfg := &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore, CoreSocket: f.Fake.Socket()}}
	cfg.Layouts.Default = "none"
	cfg.Workspaces = []models.Workspace{{Name: "fixture", Path: root}}
	return cfg
}

func CorePRWorkspace(cfg *models.Config) pullrequest.Workspace {
	return pullrequest.Workspace{Path: cfg.Workspaces[0].Path, Branch: "pr-32", SessionName: "kwt-workspace-pr-32", Generation: CoreGeneration, TmuxSocketName: "kwt-pr-stale", TmuxAttachMode: models.TmuxAttachProtected}
}
