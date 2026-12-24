package workspace

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kwt/pkg/models"
)

func TestKillCommandHintCanBeCopied(t *testing.T) {
	assert.Contains(t, KillCommandHint(Endpoint{SessionName: "topic"}), "topic")
	assert.Equal(t, "kwt tmux kill", KillCommandHint(Endpoint{SessionName: "topic\u202e"}))
	assert.Equal(t, "kwt herdr kill", KillCommandHint(Endpoint{Runtime: models.WorkspaceBackendHerdrCore, Address: "t1\u202e"}))
}
