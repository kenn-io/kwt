package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/maintenance"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

// Git accepts these characters in a branch name: a C1 control that starts a
// terminal command, and one that reverses the text after it.
const deceptiveName = "topic\u009b2J\u202egnp"

func TestCommandErrorsAreSafeToPrint(t *testing.T) {
	root := &cobra.Command{Use: "kwt", SilenceUsage: true}
	cause := &maintenanceCommandError{code: 7, err: errors.New("cannot open " + deceptiveName)}
	root.AddCommand(&cobra.Command{Use: "open", RunE: func(*cobra.Command, []string) error { return cause }})
	printErrorsSafely(root)
	var output bytes.Buffer
	root.SetErr(&output)
	root.SetArgs([]string{"open"})

	err := root.Execute()

	assert.Equal(t, "Error: cannot open topic\\x9b2J\\u202egnp\n", output.String())
	var coded interface{ ExitCode() int }
	require.ErrorAs(t, err, &coded, "the exit status survives")
	assert.Equal(t, 7, coded.ExitCode())
}

func TestErrorsBeforeACommandRunsAreSafeToPrint(t *testing.T) {
	fail := func(*cobra.Command, []string) error { return errors.New("cannot read " + deceptiveName) }
	for name, command := range map[string]*cobra.Command{
		"hook":        {Use: "open", RunE: func(*cobra.Command, []string) error { return nil }, PreRunE: fail},
		"parent hook": {Use: "open", RunE: func(*cobra.Command, []string) error { return nil }, PersistentPreRunE: fail},
		"arguments":   {Use: "open", RunE: func(*cobra.Command, []string) error { return nil }, Args: fail},
		"printed directly": {Use: "open", RunE: func(cmd *cobra.Command, _ []string) error {
			return writeCommandFailure(cmd, service.Descriptor{Code: service.Internal, Message: deceptiveName}, 1, false, "open")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			root := &cobra.Command{Use: "kwt", SilenceUsage: true}
			root.AddCommand(command)
			printErrorsSafely(root)
			var output bytes.Buffer
			root.SetErr(&output)
			root.SetArgs([]string{"open"})
			require.Error(t, root.Execute())
			assert.Contains(t, output.String(), `topic\x9b2J\u202egnp`)
			assert.NotContains(t, output.String(), "\u202e")
		})
	}
}

func TestNamesAreSafeToPrint(t *testing.T) {
	list, err := captureListStdout(t, func() error {
		ui.New(&models.UIConfig{}).PrintWorktrees([]models.Worktree{{Branch: deceptiveName, Path: "/w/" + deceptiveName}}, true)
		ui.New(&models.UIConfig{}).PrintBranches([]models.Branch{{Name: deceptiveName}})
		return nil
	})
	require.NoError(t, err)
	doctor := renderDoctorHuman(maintenance.Report{Summary: maintenance.Summary{Findings: 1, ManualFindings: 1}, Repositories: []maintenance.RepositoryReport{{
		Root:     "/repo",
		Findings: []maintenance.Finding{{Path: "/w/" + deceptiveName, Message: deceptiveName}},
	}}}, doctorRenderOptions{Width: 100})
	for _, output := range []string{list, doctor} {
		assert.Contains(t, output, `topic\x9b2J\u202egnp`)
		assert.NotContains(t, output, "\u009b")
		assert.NotContains(t, output, "\u202e")
	}
}
