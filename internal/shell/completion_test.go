package shell

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func TestCompletionScripts(t *testing.T) {
	root := &cobra.Command{Use: "kwt"}
	root.AddCommand(CompletionCommand)
	t.Cleanup(func() { root.RemoveCommand(CompletionCommand) })
	tests := []struct {
		name          string
		shell         string
		cmd           *cobra.Command
		launchShell   bool
		wantContains  []string
		wantNotPrefix []string
	}{
		{
			name:          "bash with launch_shell true omits wrapper",
			shell:         "bash",
			cmd:           completionBashCmd,
			launchShell:   true,
			wantContains:  []string{"__start_kwt", "COMPREPLY"},
			wantNotPrefix: []string{"__KWT_CD_SHIM"},
		},
		{
			name:         "bash with launch_shell false appends cd wrapper",
			shell:        "bash",
			cmd:          completionBashCmd,
			launchShell:  false,
			wantContains: []string{"__start_kwt", "__KWT_CD_SHIM", "kwt()", "__kwt_shim_cd", "cd)"},
		},
		{
			name:          "zsh with launch_shell true omits wrapper",
			shell:         "zsh",
			cmd:           completionZshCmd,
			launchShell:   true,
			wantContains:  []string{"compdef"},
			wantNotPrefix: []string{"__KWT_CD_SHIM"},
		},
		{
			name:         "zsh with launch_shell false appends cd wrapper",
			shell:        "zsh",
			cmd:          completionZshCmd,
			launchShell:  false,
			wantContains: []string{"compdef", "__KWT_CD_SHIM", "__kwt_shim_cd", "cd)"},
		},
		{
			name:          "fish with launch_shell true omits wrapper",
			shell:         "fish",
			cmd:           completionFishCmd,
			launchShell:   true,
			wantContains:  []string{"complete -c kwt"},
			wantNotPrefix: []string{"__KWT_CD_SHIM"},
		},
		{
			name:         "fish with launch_shell false appends cd wrapper",
			shell:        "fish",
			cmd:          completionFishCmd,
			launchShell:  false,
			wantContains: []string{"complete -c kwt", "__KWT_CD_SHIM", "__kwt_shim_cd", "case cd"},
		},
		{
			name:          "powershell outputs completion without shim",
			shell:         "powershell",
			cmd:           completionPowershellCmd,
			launchShell:   false,
			wantContains:  []string{"Register-ArgumentCompleter"},
			wantNotPrefix: []string{"__KWT_CD_SHIM"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(func() { viper.Reset() })
			viper.Set("cd.launch_shell", tt.launchShell)

			var buf bytes.Buffer
			root.SetOut(&buf)
			tt.cmd.SetOut(&buf)
			root.SetArgs([]string{"completion", tt.shell})

			if err := root.Execute(); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}

			output := buf.String()
			for _, want := range tt.wantContains {
				if !strings.Contains(output, want) {
					t.Errorf("%s completion should contain %q", tt.shell, want)
				}
			}
			for _, absent := range tt.wantNotPrefix {
				if strings.Contains(output, absent) {
					t.Errorf("%s completion should not contain %q", tt.shell, absent)
				}
			}
		})
	}
}
