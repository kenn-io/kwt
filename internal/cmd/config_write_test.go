package cmd

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

// configSet runs the real `kwt config set` on a file with these contents and
// returns the file afterwards.
func configSet(t *testing.T, local bool, contents, key, value string) (string, error) {
	t.Helper()
	home, repo := t.TempDir(), t.TempDir()
	t.Setenv("KWT_HOME", home)
	t.Chdir(repo)
	viper.Reset()
	oldErr, oldSkip, oldLocal := cli.ConfigInitErr, skipConfigInit, configSetLocal
	t.Cleanup(func() {
		cli.ConfigInitErr, skipConfigInit, configSetLocal = oldErr, oldSkip, oldLocal
		rootCmd.SetArgs(nil)
		viper.Reset()
	})
	skipConfigInit = false
	path := filepath.Join(home, "config.toml")
	if local {
		path = filepath.Join(repo, ".kwt.toml")
	}
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))

	rootCmd.SetArgs([]string{"config", "set", "--local=" + strconv.FormatBool(local), key, value})
	setErr := rootCmd.Execute()

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(after), setErr
}

func TestConfigSetRefusalLeavesTheFileUntouched(t *testing.T) {
	const malformed = "[naming]\ntemplate = 'x'\n[ui\nicons = true\n"
	for _, tc := range []struct {
		name, contents, key, value string
		local                      bool
	}{
		{"malformed local file", malformed, "cd.launch_shell", "false", true},
		{"malformed global file", malformed, "cd.launch_shell", "false", false},
		{"workspace registry", "[[workspaces]]\nname = 'one'\npath = '/one'\n", "workspaces.name", "off", false},
		{"project registry", "[[projects]]\nname = 'one'\npath = '/one'\n", "projects", "[]", false},
		{"project registry in another letter case", "[[projects]]\nname = 'one'\npath = '/one'\n", "Projects", "[]", false},
		{"key in the project registry", "[[projects]]\nname = 'one'\npath = '/one'\n", "projects.path", "/two", false},
		{"trusted merge drivers in another letter case", "[ui]\nicons = true\n", "Pull_Request.Trusted_Merge_Drivers", "true", true},
		{"trusted merge drivers", "[pull_request]\ntrusted_merge_drivers = ['safe']\n", "pull_request.trusted_merge_drivers", "true", false},
		{"trusted merge drivers in a repository", "[ui]\nicons = true\n", "pull_request.trusted_merge_drivers", "true", true},
		{"table", "[agents]\ncodex = 'codex'\n", "agents", "off", false},
		{"unknown table", "[custom]\nkept = 1\n", "custom", "off", false},
		{"table spelled two ways", "[UI]\nicons = true\n[Ui]\ntilde_home = true\n", "ui.icons", "false", false},
		{"key below a list", "[layouts]\npresets = []\n", "layouts.presets.name", "x", false},
		{"key below a missing list", "[ui]\nicons = true\n", "repository_settings.foo", "x", false},
		{"empty sanitize rule", "[ui]\nicons = true\n", "naming.sanitize_chars.", "-", false},
		{"value outside the allowed set", "[daemon]\nauto_restart = 'never'\n", "daemon.auto_restart", "sometimes", false},
		{"setting that needs another", "[ui]\nicons = true\n", "workspace.backend", "herdr-core", false},
		{
			"needed setting in a file that is already invalid",
			"[daemon]\nauto_restart = 'invalid'\n[workspace]\nbackend = 'herdr-core'\ncore_socket = " +
				strconv.Quote(filepath.Join(t.TempDir(), "core.sock")) + "\n",
			"workspace.core_socket", "", false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after, err := configSet(t, tc.local, tc.contents, tc.key, tc.value)
			require.Error(t, err)
			assert.Equal(t, tc.contents, after)
		})
	}
}

func TestConfigSetChangesOnlyTheRequestedSetting(t *testing.T) {
	const contents = `created = 2026-01-02
[UI]
Icons = true
[daemon]
auto_restart = "invalid"
[naming.sanitize_chars]
"." = ["invalid"]
"x" = "small"
[custom]
"Dotted.Key" = [{ Inner = 1.0 }]
[Custom]
kept = "beside its lower-case twin"
[[projects]]
path = "/widget"
FuturePolicy = "keep"
`
	for _, tc := range []struct {
		key, value string
		at         []string
		want       any
	}{
		{"ui.icons", "false", []string{"UI", "Icons"}, false},
		{"naming.template", "0007", []string{"naming", "template"}, "0007"},
		{"naming.sanitize_chars.X", "large", []string{"naming", "sanitize_chars", "X"}, "large"},
		{"naming.sanitize_chars..", "-", []string{"naming", "sanitize_chars", "."}, "-"},
		{"daemon.auto_restart", "never", []string{"daemon", "auto_restart"}, "never"},
		{"daemon.idle_timeout", "2h", []string{"daemon", "idle_timeout"}, "2h"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			var want, got map[string]any
			require.NoError(t, toml.Unmarshal([]byte(contents), &want))
			table, last := want, len(tc.at)-1
			for _, name := range tc.at[:last] {
				table = table[name].(map[string]any)
			}
			table[tc.at[last]] = tc.want

			after, err := configSet(t, false, contents, tc.key, tc.value)

			require.NoError(t, err)
			require.NoError(t, toml.Unmarshal([]byte(after), &got))
			assert.Equal(t, want, got)
		})
	}
}

func TestDottedAgentConfigSetAndGet(t *testing.T) {
	const command = "codex -m gpt-4.1"
	contents := "[worktree]\nbasedir = " + strconv.Quote(t.TempDir()) + "\n[agents]\ngpt-41 = 'codex -m gpt-41'\n"
	after, err := configSet(t, false, contents, "agents.gpt-4.1", command)
	require.NoError(t, err)
	var stored struct {
		Agents map[string]string
	}
	require.NoError(t, toml.Unmarshal([]byte(after), &stored))
	assert.Equal(t, map[string]string{"gpt-4.1": command, "gpt-41": "codex -m gpt-41"}, stored.Agents)

	rootCmd.SetArgs([]string{"config", "get", "agents.gpt-4.1"})
	output, err := cmdtest.CaptureStdout(t, rootCmd.Execute)
	require.NoError(t, err)
	assert.Equal(t, command+"\n", output)
}
