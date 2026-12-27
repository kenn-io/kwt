package agents

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/rex"
)

// A script reads one terminal per line.
func TestTerminalListsKeepOneRowPerTerminal(t *testing.T) {
	label := "dev\tx\tlive\nt9\tfake\tkilled"
	var rexOutput bytes.Buffer
	require.NoError(t, writeRexTerminals(&rexOutput, []rex.Terminal{{SessionLabel: label, WindowLabel: label, Name: label, SessionID: "s", BlockID: "b"}}))
	assert.Equal(t, 1, strings.Count(rexOutput.String(), "\n"))
	assert.Equal(t, 3, strings.Count(rexOutput.String(), "\t"))
	assert.Contains(t, rexOutput.String(), `dev\x09x\x09live\x0at9`)

	cmdtest.InitConfig(t, t.TempDir())
	client := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", State: "live", Labels: map[string]string{"kwt.identifier": label}}}}
	herdrOutput := runHerdrList(t, client)
	assert.Equal(t, 2, strings.Count(herdrOutput, "\n"), "a header and one terminal")
	assert.Contains(t, herdrOutput, `\x0at9`)
}

func TestHerdrRenameEscapesOnlyItsMessage(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	client := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", State: "live"}}}
	command := newHerdrRenameCommand(client)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"t1", "--", cmdtest.DeceptiveName})
	require.NoError(t, command.Execute())
	assert.Equal(t, cmdtest.DeceptiveName, client.renameID)
	assert.Contains(t, output.String(), `topic\x9b2J\u202egnp`)
}
