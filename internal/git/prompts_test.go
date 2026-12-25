package git

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SSH starts another ssh for a jump host. That one gets no options from kwt, but
// it does get the environment.
const noAskpass = "SSH_ASKPASS=false SSH_ASKPASS_REQUIRE=force "

func TestNewWithoutPromptsAsksSSHNotToPrompt(t *testing.T) {
	for _, tt := range []struct{ name, environment, program, config, askpass, display, wayland, want string }{
		{name: "default", want: noAskpass + "ssh -o BatchMode=yes"},
		{name: "environment", environment: "ssh -i key", config: "ssh -i other", want: noAskpass + "ssh -o BatchMode=yes -i key"},
		{name: "config", config: `"/usr/bin/ssh" -i key`, want: noAskpass + `"/usr/bin/ssh" -o BatchMode=yes -i key`},
		{name: "path with spaces", environment: `'/opt/my tools/ssh' -4`, want: noAskpass + `'/opt/my tools/ssh' -o BatchMode=yes -4`},
		{name: "escaped space", environment: `/opt/my\ tools/ssh -4`, want: noAskpass + `/opt/my\ tools/ssh -o BatchMode=yes -4`},
		{name: "prompts allowed", environment: "ssh -o BatchMode=no", want: noAskpass + "ssh -o BatchMode=yes -o BatchMode=no"},
		{name: "OpenSSH in GIT_SSH", program: "/opt/my tools/ssh", want: noAskpass + `'/opt/my tools/ssh' -o BatchMode=yes`},
		{name: "leading space", environment: " ssh -4", want: noAskpass + "ssh -o BatchMode=yes -4"},
		{name: "blank", environment: "  ", want: "  "},
		{name: "own window", askpass: "Force"},
		{name: "own window on a desktop", askpass: "prefer", display: ":0", want: "SSH_ASKPASS_REQUIRE=force ssh"},
		{name: "own window on Wayland", askpass: "prefer", wayland: "wayland-0", config: "A=1 ssh -4", want: "A=1 SSH_ASKPASS_REQUIRE=force ssh -4"},
		{name: "variable before the program", environment: "SSH_AUTH_SOCK='/run/my agent' A=1 ssh -4", want: "SSH_AUTH_SOCK='/run/my agent' A=1 " + noAskpass + "ssh -o BatchMode=yes -4"},
		{name: "variable in the config", config: "A=1 ssh", want: "A=1 " + noAskpass + "ssh -o BatchMode=yes"},
		{name: "variable before another program", environment: "A=1 plink -i key", want: "A=1 plink -i key"},
		{name: "own window in the command", environment: "SSH_ASKPASS_REQUIRE='force' ssh", want: "SSH_ASKPASS_REQUIRE='force' ssh"},
		{name: "own window turned off in the command", askpass: "force", environment: "SSH_ASKPASS_REQUIRE=never ssh", want: "SSH_ASKPASS_REQUIRE=never " + noAskpass + "ssh -o BatchMode=yes"},
		{name: "no desktop for the window", askpass: "prefer", want: noAskpass + "ssh -o BatchMode=yes"},
		{name: "own window never", askpass: "never", display: ":0", want: noAskpass + "ssh -o BatchMode=yes"},
		{name: "other program", config: "plink -i key"},
		{name: "other program in GIT_SSH", program: "plink"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := t.TempDir()
			gitOutput(t, path, "init")
			t.Setenv("GIT_SSH_COMMAND", tt.environment)
			t.Setenv("GIT_SSH", tt.program)
			t.Setenv("SSH_ASKPASS_REQUIRE", tt.askpass)
			t.Setenv("DISPLAY", tt.display)
			t.Setenv("WAYLAND_DISPLAY", tt.wayland)
			if tt.config != "" {
				gitOutput(t, path, "config", "core.sshCommand", tt.config)
			}

			execution, err := NewWithoutPrompts(path).WorktreeExecution(nil, nil)

			require.NoError(t, err)
			got := ""
			for _, entry := range execution.Runner.Env {
				if value, ok := strings.CutPrefix(entry, "GIT_SSH_COMMAND="); ok {
					got = value
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNewWithoutPromptsReadsWindowsVariablesInAnyCase(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows ignores the case of a variable name")
	}
	environment := []string{"git_ssh_command=ssh -i key"}
	assert.Equal(t, noAskpass+"ssh -o BatchMode=yes -i key", sshCommandWithoutPrompts(t.TempDir(), environment))
}
