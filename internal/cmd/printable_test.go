package cmd

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/maintenance"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/rex"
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

func TestExpirePrintsASafePath(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	repo := newTUITestRepo(t)
	runTUITestGit(t, repo, "worktree", "add", "-b", "feature", filepath.Join(newShortTUITestRoot(t), deceptiveName))
	t.Chdir(repo)
	for _, lifetime := range []string{"1d", expireNever} {
		cmd, stdout, _ := fleetTestCommand()
		require.NoError(t, runExpire(cmd, []string{"feature", lifetime}))
		assert.Contains(t, stdout.String(), `topic\x9b2J\u202egnp`)
		assert.NotContains(t, stdout.String(), "\u202e")
	}
}

func TestUntrustedConfigNoticeIsSafeToPrint(t *testing.T) {
	notice := config.UntrustedConfigNotice("/w/" + deceptiveName + "/.kwt.toml")
	assert.Contains(t, notice, `/w/topic\x9b2J\u202egnp/.kwt.toml`)
	assert.NotContains(t, notice, "\u202e")
}

// A script reads one terminal per line.
func TestTerminalListsKeepOneRowPerTerminal(t *testing.T) {
	label := "dev\tx\tlive\nt9\tfake\tkilled"
	var rexOutput bytes.Buffer
	require.NoError(t, writeRexTerminals(&rexOutput, []rex.Terminal{{SessionLabel: label, WindowLabel: label, Name: label, SessionID: "s", BlockID: "b"}}))
	assert.Equal(t, 1, strings.Count(rexOutput.String(), "\n"))
	assert.Equal(t, 3, strings.Count(rexOutput.String(), "\t"))
	assert.Contains(t, rexOutput.String(), `dev\x09x\x09live\x0at9`)

	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", State: "live", Labels: map[string]string{"kwt.identifier": label}}}}
	herdrOutput := runHerdrList(t, client)
	assert.Equal(t, 2, strings.Count(herdrOutput, "\n"), "a header and one terminal")
	assert.Contains(t, herdrOutput, `\x0at9`)
}

func TestHerdrRenameEscapesOnlyItsMessage(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", State: "live"}}}
	command := newHerdrRenameCommand(client)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"t1", "--", deceptiveName})
	require.NoError(t, command.Execute())
	assert.Equal(t, deceptiveName, client.renameID)
	assert.Contains(t, output.String(), `topic\x9b2J\u202egnp`)
}
