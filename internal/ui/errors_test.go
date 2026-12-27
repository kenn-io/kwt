package ui

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

// Git accepts these characters in a branch name: a C1 control that starts a
// terminal command, and one that reverses the text after it.
const deceptiveName = "topic\u009b2J\u202egnp"

func TestPrintErrorsSafely(t *testing.T) {
	cause := errors.New("cannot open " + deceptiveName)
	succeed := func(*cobra.Command, []string) error { return nil }
	fail := func(*cobra.Command, []string) error { return cause }
	for name, command := range map[string]*cobra.Command{
		"command":     {Use: "open", RunE: fail},
		"hook":        {Use: "open", RunE: succeed, PreRunE: fail},
		"parent hook": {Use: "open", RunE: succeed, PersistentPreRunE: fail},
		"arguments":   {Use: "open", RunE: succeed, Args: fail},
	} {
		t.Run(name, func(t *testing.T) {
			root := &cobra.Command{Use: "kwt", SilenceUsage: true}
			root.AddCommand(command)
			PrintErrorsSafely(root)
			var output bytes.Buffer
			root.SetErr(&output)
			root.SetArgs([]string{"open"})

			err := root.Execute()

			assert.Equal(t, "Error: cannot open topic\\x9b2J\\u202egnp\n", output.String())
			require.ErrorIs(t, err, cause, "the exit status comes from the cause")
		})
	}
}

func TestTablesAreSafeToPrint(t *testing.T) {
	stdout := os.Stdout
	t.Cleanup(func() { os.Stdout = stdout })
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	New(&models.UIConfig{}).PrintWorktrees([]models.Worktree{{Branch: deceptiveName, Path: "/w/" + deceptiveName}}, true)
	New(&models.UIConfig{}).PrintBranches([]models.Branch{{Name: deceptiveName}})
	require.NoError(t, writer.Close())
	output, err := io.ReadAll(reader)
	require.NoError(t, err)

	assert.Contains(t, string(output), `topic\x9b2J\u202egnp`)
	assert.NotContains(t, string(output), "\u009b")
	assert.NotContains(t, string(output), "\u202e")
}
