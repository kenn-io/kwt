package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SSH starts another ssh for a jump host. That one gets no options from kwt, but
// it does get the environment.
const noAskpass = "SSH_ASKPASS=false SSH_ASKPASS_REQUIRE=force "

func TestNewWithoutPromptsAsksSSHNotToPrompt(t *testing.T) {
	for _, tt := range []struct{ name, environment, program, config, askpass, display, want string }{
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
		{name: "own window on a desktop", askpass: "prefer", display: ":0"},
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
