package cmdtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

func InitConfig(t *testing.T, baseDir string) {
	t.Helper()

	viper.Reset()
	t.Cleanup(viper.Reset)

	home := t.TempDir()
	kwtHome := filepath.Join(home, "kwt")
	require.NoError(t, os.MkdirAll(kwtHome, 0755))
	t.Setenv("HOME", home)
	t.Setenv("KWT_HOME", kwtHome)
	t.Setenv("KWT_FLEET_TOKEN", "secret")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(hub.Close)

	configText := fmt.Sprintf(`[worktree]
basedir = %q
auto_mkdir = true

[fleet]
enabled = true
host_id = "test-host"
hub_url = %q
token_env = "KWT_FLEET_TOKEN"

[layouts]
default = "shell"
auto_launch_on_add = false

[[layouts.presets]]
name = "shell"
arrange = "tiled"
panes = [""]
`, baseDir, hub.URL)
	require.NoError(t, os.WriteFile(filepath.Join(kwtHome, "config.toml"), []byte(configText), 0600))
	require.NoError(t, config.Init())
}

func IsolateHome(t *testing.T) {
	t.Helper()
	t.Setenv("KWT_HOME", t.TempDir())
}

func NewWidgetWorktrees(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	primary := filepath.Join(root, "primary")
	linked := filepath.Join(root, "linked")
	Git(t, "", "init", "-b", "main", primary)
	Git(t, primary, "config", "user.name", "Test User")
	Git(t, primary, "config", "user.email", "test@example.com")
	require.NoError(t, os.WriteFile(
		filepath.Join(primary, "README.md"),
		[]byte("# widget\n"),
		0o644,
	))
	Git(t, primary, "add", ".")
	Git(t, primary, "commit", "-m", "Initial commit")
	Git(t, primary, "worktree", "add", "-b", "feature", linked)
	worktrees, err := OpenWorktrees(t, git.New(primary)).List(t.Context(), shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	require.Len(t, worktrees, 2)
	return CanonicalPath(t, primary), CanonicalPath(t, linked)
}

func NewWidgetHome(t *testing.T, primary string) string {
	t.Helper()
	return NewHome(t, DaemonConfig+fmt.Sprintf(`
[[projects]]
repository = "github.com/acme/widget"
name = "widget"
path = %q
`, filepath.ToSlash(primary)))
}

const DaemonConfig = `[daemon]
idle_timeout = "2h"
auto_restart = "newer"
replacement_grace = "200ms"
`

func NewHome(t *testing.T, body string) string {
	t.Helper()
	home := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte(body),
		0o600,
	))
	return home
}
