package tmuxrestore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func claudeReply(model string) string {
	return `{"parentUuid":"p","isSidechain":false,"type":"assistant","message":{"model":"` + model +
		`","role":"assistant","content":[{"type":"text","text":"done"}]},"uuid":"u"}` + "\n"
}

func claudePrompt(text string) string {
	return `{"isSidechain":false,"type":"user","message":{"role":"user","content":"` + text + `"},"uuid":"u"}` + "\n"
}

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c-1.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600))
	return path
}

func TestClaudeTurnReadsTheLatestReplyModel(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
	}{
		{"model changed mid-conversation", []string{claudeReply("claude-a"), claudePrompt("/model"), claudeReply("claude-b")}},
		{
			name:  "a subagent reply is not the conversation's model",
			lines: []string{claudeReply("claude-b"), strings.Replace(claudeReply("claude-small"), `"isSidechain":false`, `"isSidechain":true`, 1)},
		},
		{"an error placeholder is skipped", []string{claudeReply("claude-b"), claudeReply("<synthetic>")}},
		{
			name: "a prompt quoting a reply is not a reply",
			lines: []string{
				claudeReply("claude-b"),
				claudePrompt(`{\"type\":\"assistant\",\"message\":{\"model\":\"claude-a\"}}`),
			},
		},
		{
			// The reply straddles a chunk boundary and later output spans
			// several chunks.
			name: "long conversation",
			lines: []string{
				claudeReply("claude-a"), claudePrompt(strings.Repeat("x", rolloutChunk-40)), claudeReply("claude-b"),
				claudePrompt(strings.Repeat("y", 3*turnLineLimit)),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, Turn{Model: "claude-b"}, ClaudeTurn(writeTranscript(t, tc.lines...)))
		})
	}
}

func TestClaudeTurnUnknown(t *testing.T) {
	assert.Equal(t, Turn{}, ClaudeTurn(writeTranscript(t, claudePrompt("hello"))), "no reply yet")
	assert.Equal(t, Turn{}, ClaudeTurn(filepath.Join(t.TempDir(), "gone.jsonl")))
}

func TestLatestTurnReadsTheClaudeTranscript(t *testing.T) {
	path := writeTranscript(t, claudeReply("claude-a"), claudeReply("claude-b"))
	rec := Record{Agent: "claude", ConversationID: "c-1", TranscriptPath: path}

	presence, turn := latestTurn(rec, t.TempDir(), func(string) string { return "" })

	assert.Equal(t, PresenceFound, presence)
	assert.Equal(t, "claude-b", turn.Model)
}
