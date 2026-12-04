package agentstate

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
)

func TestFormatRexOSC7501(t *testing.T) {
	assert.Equal(t, "\x1b]7501;id=kwt:state=working:app=claude\x1b\\", FormatRexOSC7501(Working, "claude"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=blocked:kind=permission:app=claude\x1b\\", FormatRexOSC7501(Approval, "claude"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=blocked:kind=question:app=codex\x1b\\", FormatRexOSC7501(Input, "codex"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=done:app=agy\x1b\\", FormatRexOSC7501(Done, "agy"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=working\x1b\\", FormatRexOSC7501(Working, "bad:app;name"))
	assert.Equal(t, "", FormatRexOSC7501(State("bogus"), "claude"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=clear\x1b\\", FormatRexClearOSC7501())
}

func TestRexRecorderGatesOnEnvironmentAndMapsHookEvents(t *testing.T) {
	var written []string
	rec := RexRecorder{
		blockID:     "block:01a1",
		termProgram: "rex",
		writeSequence: func(_ context.Context, seq string) error {
			written = append(written, seq)
			return nil
		},
	}
	handler := Handler{
		Agent:    agenthook.AgentClaude,
		Recorder: rec,
		Now:      func() time.Time { return time.Unix(1_800_000_000, 0) },
	}

	events := []string{
		claudePayload("SessionStart", `"source":"startup"`),
		claudePayload("UserPromptSubmit", `"prompt":"hi"`),
		claudePayload("PermissionRequest", `"tool_name":"Bash","tool_input":{}`),
		claudePayload("PreToolUse", `"tool_name":"AskUserQuestion","tool_input":{}`),
		claudePayload("Stop", ""),
		claudePayload("SessionEnd", `"reason":"prompt_input_exit"`),
	}
	for _, ev := range events {
		require.NoError(t, agenthook.Handle(t.Context(), agenthook.AgentClaude, strings.NewReader(ev), io.Discard, handler))
	}
	assert.Equal(t, []string{
		"\x1b]7501;id=kwt:state=clear\x1b\\",
		"\x1b]7501;id=kwt:state=working:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=blocked:kind=permission:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=blocked:kind=question:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=done:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=clear\x1b\\",
	}, written)

	// Nested tmux inside Rex skips Rex OSC reporting.
	nested := rec
	nested.tmux = "/tmp/tmux-501/default,1,0"
	written = nil
	require.NoError(t, nested.Record(t.Context(), "working 1800000000 claude"))
	assert.Empty(t, written)

	// Non-Rex terminal that inherited REX_BLOCK skips reporting.
	leaked := rec
	leaked.termProgram = "ghosthub"
	require.NoError(t, leaked.Record(t.Context(), "working 1800000000 claude"))
	assert.Empty(t, written)
}

func TestNewRexRecorderReadsCoreTerminalEnvironment(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "")
	require.NoError(t, os.Unsetenv("REX_BLOCK"))
	t.Setenv("HC_TERMINAL_ID", "t469")

	var written []string
	rec := NewRexRecorder()
	rec.writeSequence = func(_ context.Context, seq string) error {
		written = append(written, seq)
		return nil
	}
	require.NoError(t, rec.Record(t.Context(), "working 1800000000 claude"))
	assert.NotEmpty(t, written)

	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("HC_TERMINAL_ID", "")
	written = nil
	rec = NewRexRecorder()
	rec.writeSequence = func(_ context.Context, seq string) error {
		written = append(written, seq)
		return nil
	}
	require.NoError(t, rec.Record(t.Context(), "working 1800000000 claude"))
	assert.Empty(t, written)
}

func TestRexRecorderMapsHookEventsForCoreTerminal(t *testing.T) {
	var written []string
	rec := RexRecorder{
		coreTerminal: "t469",
		writeSequence: func(_ context.Context, seq string) error {
			written = append(written, seq)
			return nil
		},
	}
	handler := Handler{
		Agent:    agenthook.AgentClaude,
		Recorder: rec,
		Now:      func() time.Time { return time.Unix(1_800_000_000, 0) },
	}

	for _, ev := range []string{
		claudePayload("SessionStart", `"source":"startup"`),
		claudePayload("UserPromptSubmit", `"prompt":"hi"`),
		claudePayload("PermissionRequest", `"tool_name":"Bash","tool_input":{}`),
		claudePayload("PreToolUse", `"tool_name":"AskUserQuestion","tool_input":{}`),
		claudePayload("Stop", ""),
		claudePayload("SessionEnd", `"reason":"prompt_input_exit"`),
	} {
		require.NoError(t, agenthook.Handle(t.Context(), agenthook.AgentClaude, strings.NewReader(ev), io.Discard, handler))
	}
	assert.Equal(t, []string{
		"\x1b]7501;id=kwt:state=clear\x1b\\",
		"\x1b]7501;id=kwt:state=working:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=blocked:kind=permission:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=blocked:kind=question:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=done:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=clear\x1b\\",
	}, written)

	// Nested tmux takes precedence over Core reporting.
	rec.tmux = "/tmp/tmux-501/default,1,0"
	written = nil
	require.NoError(t, rec.Record(t.Context(), "working 1800000000 claude"))
	assert.Empty(t, written)
}

func TestIsCodexAppServer(t *testing.T) {
	daemon := "/codex-home/packages/app-server-daemon/bin/codex"
	assert.True(t, IsCodexAppServer("codex", []string{daemon, "app-server", "--managed-daemon"}))
	assert.True(t, IsCodexAppServer("node", []string{"node", "/lib/@openai/codex/bin/codex.js", "app-server"}))
	assert.False(t, IsCodexAppServer("codex", []string{"codex", "-m", "gpt-5"}))
	assert.False(t, IsCodexAppServer("codex", []string{"codex", "--no-daemon", "-C", "app-server", "--add-dir", "app-server"}))
	assert.False(t, IsCodexAppServer("claude", []string{"claude", "app-server"}))
}
