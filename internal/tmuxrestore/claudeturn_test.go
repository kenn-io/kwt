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

// claudeInterrupt is the entry Claude Code writes when the person stops a
// turn with Esc. interruptedMessageId names the reply it stopped.
func claudeInterrupt(text string) string {
	return `{"isSidechain":false,"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + text +
		`"}]},"interruptedMessageId":"msg_1","uuid":"u"}` + "\n"
}

// claudeBareInterrupt is the Esc entry as Claude Code also writes it, without
// naming the reply it stopped.
func claudeBareInterrupt(text string) string {
	return strings.Replace(claudeInterrupt(text), `,"interruptedMessageId":"msg_1"`, "", 1)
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

func TestClaudeTurnStoppedByThePerson(t *testing.T) {
	const esc = "[Request interrupted by user]"
	toolUse := strings.Replace(claudeReply("claude-b"), `{"type":"text","text":"done"}`, `{"type":"tool_use","id":"t","name":"Bash"}`, 1)
	toolResult := `{"isSidechain":false,"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"Exit code 137"}]}}` + "\n"
	bookkeeping := `{"type":"last-prompt","lastPrompt":"p"}` + "\n" + `{"type":"cost-state"}` + "\n"
	sidechain := strings.Replace(claudeReply("claude-small"), `"isSidechain":false`, `"isSidechain":true`, 1)
	thinking := strings.Replace(claudeReply("claude-b"), `{"type":"text","text":"done"}`, `{"type":"thinking","thinking":"hm"}`, 1)
	rejected := `{"isSidechain":false,"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"The user doesn't want to proceed with this tool use.","is_error":true}]}}` + "\n"
	withImage := `{"isSidechain":false,"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + esc +
		`"},{"type":"image","source":{}}]}}` + "\n"
	cases := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"Esc while replying", []string{claudePrompt("go"), claudeReply("claude-b"), claudeInterrupt(esc)}, true},
		{"Esc during a tool", []string{toolUse, toolResult, claudeInterrupt("[Request interrupted by user for tool use]")}, true},
		{"entries that are not the conversation follow", []string{claudeReply("claude-b"), claudeInterrupt(esc), bookkeeping, sidechain}, true},
		{"a new prompt follows Esc", []string{claudeReply("claude-b"), claudeInterrupt(esc), claudePrompt("go on")}, false},
		{"a reply follows Esc", []string{claudeInterrupt(esc), claudePrompt("go on"), claudeReply("claude-b")}, false},
		{
			"a prompt too long to read follows Esc",
			[]string{claudeReply("claude-b"), claudeInterrupt(esc), claudePrompt(strings.Repeat("y", 3*turnLineLimit))},
			false,
		},
		{"the server was lost while replying", []string{claudePrompt("go"), claudeReply("claude-b")}, false},
		{"the server was lost during a tool", []string{claudePrompt("go"), toolUse, toolResult}, false},
		{"Esc while thinking, without the reply's id", []string{claudePrompt("go"), thinking, claudeBareInterrupt(esc)}, true},
		{"Esc on a tool, without the reply's id", []string{toolUse, rejected, claudeBareInterrupt("[Request interrupted by user for tool use]")}, true},
		{"Esc before any reply, without the reply's id", []string{claudePrompt("go"), claudeBareInterrupt(esc)}, true},
		{"a prompt quotes the interruption", []string{claudeReply("claude-b"), claudePrompt(esc + ` \"interruptedMessageId\":\"msg_1\"`)}, false},
		{"a prompt is the interruption's text", []string{claudeReply("claude-b"), claudePrompt(esc)}, false},
		{"a prompt with an image is the interruption's text", []string{claudeReply("claude-b"), withImage}, false},
		{"a subagent was interrupted", []string{
			claudeReply("claude-b"),
			strings.Replace(claudeInterrupt(esc), `"isSidechain":false`, `"isSidechain":true`, 1),
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ClaudeTurn(writeTranscript(t, tc.lines...)).Stopped)
		})
	}
}

func TestClaudeTurnReadsTheModelBehindAnInterruption(t *testing.T) {
	turn := ClaudeTurn(writeTranscript(t, claudeReply("claude-b"), claudeInterrupt("[Request interrupted by user]")))

	assert.Equal(t, Turn{Model: "claude-b", Stopped: true}, turn)
}

func TestCutShortSkipsAClaudeTurnThePersonStopped(t *testing.T) {
	pane := Pane{
		Resume:   &Record{Agent: "claude"},
		Activity: &Activity{State: "working", Agent: "claude"},
	}

	assert.True(t, cutShort(pane, Turn{}), "the server's loss ended the turn")
	assert.False(t, cutShort(pane, Turn{Stopped: true}), "Esc ended the turn first")
}
