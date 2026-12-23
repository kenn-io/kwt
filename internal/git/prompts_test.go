package git

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewWithoutPromptsAsksSSHNotToPrompt(t *testing.T) {
	for _, tt := range []struct{ name, environment, program, config, want string }{
		{name: "default", want: "ssh -o BatchMode=yes"},
		{name: "environment", environment: "ssh -i key", config: "ssh -i other", want: "ssh -i key -o BatchMode=yes"},
		{name: "config", config: `"/usr/bin/ssh" -i key`, want: `"/usr/bin/ssh" -i key -o BatchMode=yes`},
		{name: "other program", config: "plink -i key"},
		{name: "other program in GIT_SSH", program: "plink"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := t.TempDir()
			gitOutput(t, path, "init")
			t.Setenv("GIT_SSH_COMMAND", tt.environment)
			t.Setenv("GIT_SSH", tt.program)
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
