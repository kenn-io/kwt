package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

func TestInitNeverWritesConfig(t *testing.T) {
	for _, tc := range []struct{ name, contents string }{
		{"comments and missing defaults", "# mine\n[worktree]\nbasedir = \"~/wt\" # fast disk\n"},
		{"legacy values", "projects = '[]'\n[agents]\ncodex = ''\n[naming]\ntemplate = '" + legacyDefaultNamingTemplate + "'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			home := t.TempDir()
			t.Setenv("KWT_HOME", home)
			path := filepath.Join(home, "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0o600))

			require.NoError(t, Init())
			cfg, err := Load()
			require.NoError(t, err)
			snapshot, err := LoadGlobalSnapshotAt(home)
			require.NoError(t, err)

			for _, got := range []*models.Config{cfg, snapshot.Config} {
				assert.Equal(t, defaultAgents(), got.Agents)
				assert.Equal(t, DefaultNamingTemplate, got.Naming.Template)
				assert.True(t, got.Layouts.AutoLaunchOnAdd)
				assert.Empty(t, got.Projects)
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.contents, string(data))
		})
	}
}

func TestInitWithoutAFileUsesStarterConfigInMemory(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)

	require.NoError(t, Init())
	cfg, err := Load()
	require.NoError(t, err)

	assert.Len(t, cfg.Layouts.Presets, 4)
	assert.NoFileExists(t, filepath.Join(home, "config.toml"))
}

func TestSanitizeCharsKeepLiteralKeys(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	home := t.TempDir()
	repo := t.TempDir()
	t.Setenv("KWT_HOME", home)
	t.Chdir(repo)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[naming.sanitize_chars]
"." = "-dot-"
"/" = "-slash-"
"X" = "large"
"x" = "small"
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".kwt.toml"), []byte(`
[naming.sanitize_chars]
"/" = "_"
"..." = "-dots-"
`), 0o600))
	global := map[string]string{".": "-dot-", "/": "-slash-", "X": "large", "x": "small"}
	merged := map[string]string{".": "-dot-", "/": "_", "X": "large", "x": "small", "...": "-dots-"}

	require.NoError(t, Init())
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, global, cfg.Naming.SanitizeChars)
	assert.Equal(t, "-dot-", GetValue("naming.sanitize_chars.."))
	assert.Equal(t, "large", GetValue("naming.sanitize_chars.X"))
	snapshot, err := LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	assert.Equal(t, global, snapshot.Config.Naming.SanitizeChars)

	_, err = TrustTargetConfig(DefaultTrustStorePath(), repo, nil)
	require.NoError(t, err)
	target, err := LoadForTarget(repo, false)
	require.NoError(t, err)
	assert.Equal(t, merged, target.Naming.SanitizeChars)
	resolved, err := ResolveWorkingDirectory(ResolveRequest{Home: home, WorkingDirectory: repo})
	require.NoError(t, err)
	assert.Equal(t, merged, resolved.Config.Naming.SanitizeChars)
	require.NoError(t, MergeCwdLocal())
	cfg, err = Load()
	require.NoError(t, err)
	assert.Equal(t, merged, cfg.Naming.SanitizeChars)
}

func TestUnsupportedSanitizeRuleIsNamed(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		[]byte("[naming.sanitize_chars]\n'.' = ['a']\n"), 0o600))

	_, err := LoadGlobalSnapshotAt(home)

	require.ErrorContains(t, err, "naming.sanitize_chars")
	require.ErrorContains(t, err, "[.]")
}

func TestRegistryWritesKeepUserKeys(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	one, two := t.TempDir(), t.TempDir()
	path := filepath.Join(home, "config.toml")
	contents, err := toml.Marshal(map[string]any{
		"Custom": map[string]any{"Some.Key": "kept"},
		"workspaces": []map[string]any{
			{"Name": "one", "path": one, "Color": "red"},
			{"name": "two", "path": two, "Color": "blue"},
		},
		"projects": []map[string]any{{"name": "old", "Path": one, "FuturePolicy": "kept"}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, contents, 0o600))

	_, err = RegisterWorkspace(models.Workspace{Name: "renamed", Path: one})
	require.NoError(t, err)
	require.NoError(t, UnregisterWorkspace("two"))
	require.NoError(t, RegisterProject(models.Project{Repository: "github.com/acme/widget", Name: "widget", Path: one}))
	snapshot, err := LoadGlobalSnapshotAt(home)
	require.NoError(t, err)
	require.Len(t, snapshot.Projects, 1)
	moved := snapshot.Projects[0].Persisted
	moved.Name = "moved"
	changed, err := CompareAndSwapProjectAt(home, snapshot.Projects[0], &moved)
	require.NoError(t, err)
	assert.True(t, changed)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var stored map[string]any
	require.NoError(t, toml.Unmarshal(data, &stored))
	canonical, err := normalizeProjectPath(one)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"Some.Key": "kept"}, stored["Custom"])
	assert.Equal(t, []any{map[string]any{"Name": "renamed", "path": canonical, "Color": "red"}}, stored["workspaces"])
	projects := stored["projects"].([]any)
	require.Len(t, projects, 1)
	assert.Equal(t, map[string]any{
		"name": "moved", "Path": canonical, "FuturePolicy": "kept",
		"repository": "github.com/acme/widget", "last_touched": moved.LastTouched,
	}, projects[0])
}
