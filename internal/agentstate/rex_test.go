package agentstate

import (
	"context"
	"io"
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

	for _, tc := range []struct {
		name string
		rec  RexRecorder
		want bool
	}{
		{
			name: "nested tmux inside Rex",
			rec: func() RexRecorder {
				r := rec
				r.tmux = "/tmp/tmux-501/default,1,0"
				return r
			}(),
		},
		{
			name: "non-Rex terminal with inherited block ID",
			rec: func() RexRecorder {
				r := rec
				r.termProgram = "ghosthub"
				return r
			}(),
		},
		{
			name: "Core terminal with non-Rex program",
			rec:  RexRecorder{coreTerminal: "t469", termProgram: "ghostty"},
			want: true,
		},
		{
			name: "Core terminal nested in tmux",
			rec:  RexRecorder{coreTerminal: "t469", termProgram: "ghostty", tmux: "/tmp/tmux-501/default,1,0"},
		},
		{
			name: "empty Core terminal with non-Rex program",
			rec:  RexRecorder{termProgram: "ghosthub"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			written = nil
			tc.rec.writeSequence = func(_ context.Context, seq string) error {
				written = append(written, seq)
				return nil
			}
			require.NoError(t, tc.rec.Record(t.Context(), "working 1800000000 claude"))
			if tc.want {
				assert.Equal(t, []string{"\x1b]7501;id=kwt:state=working:app=claude\x1b\\"}, written)
			} else {
				assert.Empty(t, written)
			}
		})
	}
}

func TestNewRexRecorderReadsCoreTerminalEnvironment(t *testing.T) {
	var written []string
	record := func() {
		rec := NewRexRecorder()
		rec.writeSequence = func(_ context.Context, seq string) error {
			written = append(written, seq)
			return nil
		}
		require.NoError(t, rec.Record(t.Context(), "approval 1800000000 claude"))
	}
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "ghostty")
	t.Setenv("HC_TERMINAL_ID", "t469")
	record()
	assert.Equal(t, []string{"\x1b]7501;id=kwt:state=blocked:kind=permission:app=claude\x1b\\"}, written)
}

func TestIsCodexAppServer(t *testing.T) {
	daemon := "/codex-home/packages/app-server-daemon/bin/codex"
	assert.True(t, IsCodexAppServer("codex", []string{daemon, "app-server", "--managed-daemon"}))
	assert.True(t, IsCodexAppServer("node", []string{"node", "/lib/@openai/codex/bin/codex.js", "app-server"}))
	assert.False(t, IsCodexAppServer("codex", []string{"codex", "-m", "gpt-5"}))
	assert.False(t, IsCodexAppServer("codex", []string{"codex", "--no-daemon", "-C", "app-server", "--add-dir", "app-server"}))
	assert.False(t, IsCodexAppServer("claude", []string{"claude", "app-server"}))
}
