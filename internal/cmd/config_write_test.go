package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
)

// configSetFixture isolates kwt home and the working directory, and returns
// the path of the file `config set` writes in the given mode.
func configSetFixture(t *testing.T, local bool) string {
	t.Helper()
	home := t.TempDir()
	repo := t.TempDir()
	t.Setenv("KWT_HOME", home)
	t.Chdir(repo)
	viper.Reset()
	t.Cleanup(viper.Reset)
	old := configSetLocal
	configSetLocal = local
	t.Cleanup(func() { configSetLocal = old })
	if local {
		return filepath.Join(repo, ".kwt.toml")
	}
	return filepath.Join(home, "config.toml")
}

func readTOML(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, toml.Unmarshal(data, &document))
	return document
}

func TestConfigSetRefusalsLeaveTheFileUntouched(t *testing.T) {
	const workspaces = "[[workspaces]]\nname = 'one'\npath = '/one'\n"
	for _, tc := range []struct {
		name     string
		local    bool
		contents string
		key      string
		value    string
		want     string
	}{
		{"malformed local file", true, "[naming]\ntemplate = 'x'\n[ui\ncolor = true\n", "cd.launch_shell", "false", ".kwt.toml"},
		{"malformed global file", false, "[ui\nicons = true\n", "cd.launch_shell", "false", "config.toml"},
		{"workspace registry", false, workspaces, "workspaces", "off", "kwt workspace"},
		{"workspace registry entry", false, workspaces, "Workspaces.name", "off", "kwt workspace"},
		{"global-only setting", true, "[ui]\nicons = true\n", "daemon.auto_restart", "never", "global"},
		{"value outside the allowed set", false, "[daemon]\nauto_restart = 'never'\n", "daemon.auto_restart", "sometimes", "newer or never"},
		{"another invalid value", false, "[daemon]\nauto_restart = 'sometimes'\n", "daemon.auto_restart", "always", "newer or never"},
		{"duration without a unit", false, "[ui]\nicons = true\n", "daemon.idle_timeout", "120", "duration"},
		{"boolean", false, "[ui]\nicons = true\n", "ui.icons", "maybe", "true or false"},
		{"local boolean", true, "[ui]\nicons = true\n", "ui.icons", "7", "true or false"},
		{"empty rule", false, "[ui]\nicons = true\n", "naming.sanitize_chars.", "-", "empty"},
		{"agent name with a dot", false, "[ui]\nicons = true\n", "agents.gpt.5", "codex", "agents"},
		{"whole table", false, "[agents]\ncodex = 'codex'\n", "agents", "off", "agents"},
		{"list", false, "[[layouts.presets]]\nname = 'a'\narrange = 'tiled'\npanes = ['']\n", "layouts.presets", "off", "layouts.presets"},
		{"unknown table", false, "[custom]\nkept = 1\n", "custom", "off", "custom"},
		{"dependent setting missing", false, "[ui]\nicons = true\n", "workspace.backend", "herdr-core", "core_socket"},
		{"unparsable template", false, "[ui]\nicons = true\n", "naming.template", "{{.Branch", "template"},
		{"environment in local template", true, "[ui]\nicons = true\n", "naming.template", "$HOME/{{.Branch}}", "environment"},
		{"unknown layout", false, "[ui]\nicons = true\n", "layouts.default", "bogus", "bogus"},
		{"keys that differ only in case", false, "[ui]\nicons = true\n[UI]\ntilde_home = true\n", "ui.icons", "false", "UI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := configSetFixture(t, tc.local)
			require.NoError(t, os.WriteFile(path, []byte(tc.contents), 0o600))

			err := runConfigSet(&cobra.Command{}, []string{tc.key, tc.value})

			require.ErrorContains(t, err, tc.want)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.contents, string(after))
		})
	}
}

func TestConfigSetChangesOnlyTheRequestedSetting(t *testing.T) {
	const contents = `
created = 2026-01-02
[UI]
Icons = true
[naming.sanitize_chars]
"." = "-dot-"
":" = "-"
"X" = "large"
"x" = "small"
[custom]
"Dotted.Key" = [{ Inner = 1.0 }]
[[projects]]
Path = "/widget"
FuturePolicy = "keep"
[layouts]
[[layouts.presets]]
name = "stack"
arrange = "tiled"
panes = [""]
`
	for _, tc := range []struct {
		key, value string
		change     func(map[string]any)
	}{
		{"layouts.default", "stack", func(d map[string]any) { d["layouts"].(map[string]any)["default"] = "stack" }},
		{"ui.icons", "false", func(d map[string]any) { d["UI"].(map[string]any)["Icons"] = false }},
		{"naming.template", "0007", func(d map[string]any) { d["naming"].(map[string]any)["template"] = "0007" }},
		{"naming.sanitize_chars.Y", "why", func(d map[string]any) {
			d["naming"].(map[string]any)["sanitize_chars"].(map[string]any)["Y"] = "why"
		}},
		{"naming.sanitize_chars..", "_", func(d map[string]any) {
			d["naming"].(map[string]any)["sanitize_chars"].(map[string]any)["."] = "_"
		}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			path := configSetFixture(t, false)
			require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
			want := readTOML(t, path)
			tc.change(want)

			require.NoError(t, runConfigSet(&cobra.Command{}, []string{tc.key, tc.value}))

			assert.Equal(t, want, readTOML(t, path))
		})
	}
}

func TestConfigSetCorrectsAnInvalidSetting(t *testing.T) {
	path := configSetFixture(t, false)
	require.NoError(t, os.WriteFile(path, []byte(
		"[daemon]\nauto_restart = 'sometimes'\nreplacement_grace = '-1s'\n",
	), 0o600))

	require.NoError(t, runConfigSet(&cobra.Command{}, []string{"daemon.auto_restart", "never"}))
	require.NoError(t, runConfigSet(&cobra.Command{}, []string{"daemon.replacement_grace", "1m"}))

	assert.Equal(t, map[string]any{"daemon": map[string]any{
		"auto_restart": "never", "replacement_grace": "1m",
	}}, readTOML(t, path))
}

func TestConfigSetWithoutAFileKeepsStarterPresets(t *testing.T) {
	configSetFixture(t, false)

	require.NoError(t, runConfigSet(&cobra.Command{}, []string{"layouts.default", "stack"}))

	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	assert.Equal(t, "stack", snapshot.Config.Layouts.Default)
	assert.Len(t, snapshot.Config.Layouts.Presets, 4)
}

func TestConfigSetLocalSaysWhenTheFileNeedsTrust(t *testing.T) {
	path := configSetFixture(t, true)
	cmd, _, stderr := fleetTestCommand()

	require.NoError(t, runConfigSet(cmd, []string{"ui.icons", "false"}))
	assert.Contains(t, stderr.String(), "kwt config trust")
	assert.Equal(t, map[string]any{"ui": map[string]any{"icons": false}}, readTOML(t, path))

	_, err := config.TrustTargetConfig(config.DefaultTrustStorePath(), ".", nil)
	require.NoError(t, err)
	stderr.Reset()
	require.NoError(t, runConfigSet(cmd, []string{"ui.icons", "false"}))
	assert.Empty(t, stderr.String())
}

func TestConfigGetDistinguishesUnsetFromUnknown(t *testing.T) {
	configSetFixture(t, false)
	require.NoError(t, config.Init())

	for _, key := range []string{"layouts.default", "fleet.hub.store_path", "agents.other", "pull_request.trusted_merge_drivers"} {
		err := runConfigGet(&cobra.Command{}, []string{key})
		require.ErrorContains(t, err, "not set", key)
	}
	for _, key := range []string{"layouts.defualt", "layouts.default.name", "nothing"} {
		err := runConfigGet(&cobra.Command{}, []string{key})
		require.ErrorContains(t, err, "not found", key)
	}
}
