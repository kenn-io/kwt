package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/maintenance"
	"go.kenn.io/kwt/rex"
	"go.kenn.io/kwt/service"
)

// Git accepts these characters in a branch name: a C1 control that starts a
// terminal command, and one that reverses the text after it.
const deceptiveName = "topic\u009b2J\u202egnp"

func TestReportsAndFailuresAreSafeToPrint(t *testing.T) {
	doctor := renderDoctorHuman(maintenance.Report{Summary: maintenance.Summary{Findings: 1, ManualFindings: 1}, Repositories: []maintenance.RepositoryReport{{
		Root:     "/repo",
		Findings: []maintenance.Finding{{Path: "/w/" + deceptiveName, Message: deceptiveName}},
	}}}, doctorRenderOptions{Width: 100})
	cmd, _, failure := fleetTestCommand()
	require.Error(t, writeCommandFailure(cmd, service.Descriptor{Code: service.Internal, Message: deceptiveName}, 1, false, "open"))
	for _, output := range []string{doctor, failure.String()} {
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
