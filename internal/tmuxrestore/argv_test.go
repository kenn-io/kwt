package tmuxrestore

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kwt/internal/agentstate"
)

func TestBuildLaunchClaude(t *testing.T) {
	cases := []struct {
		name     string
		argv     string
		mode     string
		want     string
		dropped  []string
		fallback bool
	}{
		{
			name: "settings kept in both value forms",
			argv: "claude --model opus --settings=/s.json --add-dir /a /b --verbose",
			want: "claude --model opus --settings=/s.json --add-dir /a /b --verbose --resume c-1",
		},
		{
			name: "tool lists kept",
			argv: "claude --allowedTools Bash Edit --disallowed-tools Write",
			want: "claude --allowedTools Bash Edit --disallowed-tools Write --resume c-1",
		},
		{
			name: "one-time actions and selectors dropped",
			argv: "claude --worktree feat --tmux -r old --session-id s1 --fork-session -c fix the bug",
			want: "claude --resume c-1",
		},
		{
			name:    "unknown flags reported by name only",
			argv:    "claude --frobnicate=secret --model opus -Zvalue",
			want:    "claude --model opus --resume c-1",
			dropped: []string{"--frobnicate", "-Z"},
		},
		{
			name: "recorded mode replaces skip-permissions and keeps bypass reachable",
			argv: "claude --dangerously-skip-permissions --model opus",
			mode: "plan",
			want: "claude --model opus --permission-mode plan --allow-dangerously-skip-permissions --resume c-1",
		},
		{
			name: "allow-only bypass is kept",
			argv: "claude --allow-dangerously-skip-permissions --permission-mode default",
			mode: "acceptEdits",
			want: "claude --allow-dangerously-skip-permissions --permission-mode acceptEdits --resume c-1",
		},
		{
			name: "no recorded mode keeps launch flags",
			argv: "claude --dangerously-skip-permissions",
			want: "claude --dangerously-skip-permissions --resume c-1",
		},
		{
			// The versioned path is gone once Claude updates; the pane's PATH
			// finds the current install.
			name: "an installed binary is started by name",
			argv: "/m/installs/2.1.329/node_modules/@anthropic-ai/claude-code/bin/claude.exe --model haiku",
			want: "claude --model haiku --resume c-1",
		},
		{
			name: "node-hosted claude keeps its script",
			argv: "node /lib/@anthropic-ai/claude-code/cli.js --model opus hello",
			want: "node /lib/@anthropic-ai/claude-code/cli.js --model opus --resume c-1",
		},
		{
			name: "node options before the script stay with node",
			argv: "node --max-old-space-size=8192 --no-warnings /lib/@anthropic-ai/claude-code/cli.js --model opus",
			want: "node --max-old-space-size=8192 --no-warnings /lib/@anthropic-ai/claude-code/cli.js --model opus --resume c-1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := Record{Agent: "claude", ConversationID: "c-1", Argv: strings.Fields(tc.argv), PermissionMode: tc.mode}
			got := BuildLaunch(rec, "claude", Turn{})
			assert.Equal(t, tc.want, strings.Join(got.Argv, " "))
			assert.Equal(t, tc.dropped, got.Dropped)
			assert.False(t, got.Fallback)
		})
	}
}

func TestBuildLaunchStartsTheConfiguredAgentProgram(t *testing.T) {
	rec := Record{Agent: "claude", ConversationID: "c-1", Argv: []string{"/m/2.1.329/bin/claude.exe", "--model", "haiku"}}

	assert.Equal(t, []string{"/opt/bin/claude", "--model", "haiku", "--resume", "c-1"},
		BuildLaunch(rec, "/opt/bin/claude --verbose", Turn{}).Argv)
	assert.Equal(t, []string{"claude", "--model", "haiku", "--resume", "c-1"},
		BuildLaunch(rec, "env FOO=1 claude", Turn{}).Argv, "a wrapper command is not the agent's program")
	// Restore runs the program without a shell, so nothing would expand ~.
	assert.Equal(t, []string{"claude", "--model", "haiku", "--resume", "c-1"},
		BuildLaunch(rec, "~/bin/claude", Turn{}).Argv, "a home-relative program is found by name instead")
}

func TestBuildLaunchCodex(t *testing.T) {
	cases := []struct {
		name    string
		argv    []string
		want    []string
		dropped []string
	}{
		{
			name: "settings and repeated overrides kept in order",
			argv: []string{"codex", "-m", "gpt-5", "--sandbox", "workspace-write", "-c", "a=b", "-c", "c=d", "--add-dir", "/x", "--search"},
			want: []string{"codex", "-m", "gpt-5", "--sandbox", "workspace-write", "-c", "a=b", "-c", "c=d", "--add-dir", "/x", "--search", "resume", "x-1"},
		},
		{
			name: "subcommands, images, and prompts dropped",
			argv: []string{"codex", "-a", "never", "-i", "shot.png", "resume", "--last", "explain this"},
			want: []string{"codex", "-a", "never", "resume", "x-1"},
		},
		{
			name: "bypass alias kept",
			argv: []string{"codex", "--yolo", "--profile", "work"},
			want: []string{"codex", "--yolo", "--profile", "work", "resume", "x-1"},
		},
		{
			name: "own-process hooks kept",
			argv: []string{"codex", "--no-daemon", "-m", "gpt-5"},
			want: []string{"codex", "--no-daemon", "-m", "gpt-5", "resume", "x-1"},
		},
		{
			// The platform binary behind npm's codex wrapper is not on PATH.
			name: "native platform binary started as codex",
			argv: []string{"/m/@openai/codex/vendor/codex-x86_64-unknown-linux-musl", "-s", "read-only"},
			want: []string{"codex", "-s", "read-only", "resume", "x-1"},
		},
		{
			name:    "unknown flag dropped",
			argv:    []string{"codex", "--telemetry", "-s", "read-only"},
			want:    []string{"codex", "-s", "read-only", "resume", "x-1"},
			dropped: []string{"--telemetry"},
		},
		{
			name:    "a config override that allows more is left out next to an unknown flag",
			argv:    []string{"codex", "--telemetry", "-c", "approval_policy = 'never'"},
			want:    []string{"codex", "-a", "on-request", "resume", "x-1"},
			dropped: []string{"--telemetry", "-c"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildLaunch(Record{Agent: "codex", ConversationID: "x-1", Argv: tc.argv}, "codex", Turn{})
			assert.Equal(t, tc.want, got.Argv)
			assert.Equal(t, tc.dropped, got.Dropped)
		})
	}
}

func TestBuildLaunchAgy(t *testing.T) {
	cases := []struct {
		name    string
		argv    []string
		want    []string
		dropped []string
	}{
		{
			// agy's installer links agy to a versioned binary.
			name: "settings kept and the installed binary started by name",
			argv: []string{
				"/m/installs/antigravity-cli/1.5.14/agy", "--model", "gemini-pro-high", "--mode", "plan",
				"--add-dir", "/x", "--add-dir", "/y", "--sandbox", "--conversation", "old",
			},
			want: []string{
				"agy", "--model", "gemini-pro-high", "--mode", "plan",
				"--add-dir", "/x", "--add-dir", "/y", "--sandbox", "--conversation", "g-1",
			},
		},
		{
			name: "prompts and one-time actions dropped",
			argv: []string{"agy", "--effort", "high", "-i", "fix the bug", "--continue", "--new-project"},
			want: []string{"agy", "--effort", "high", "--conversation", "g-1"},
		},
		{
			name: "bypass kept",
			argv: []string{"agy", "--dangerously-skip-permissions"},
			want: []string{"agy", "--dangerously-skip-permissions", "--conversation", "g-1"},
		},
		{
			name:    "unknown flag dropped",
			argv:    []string{"agy", "--telemetry", "--sandbox"},
			want:    []string{"agy", "--sandbox", "--conversation", "g-1"},
			dropped: []string{"--telemetry"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildLaunch(Record{Agent: "agy", ConversationID: "g-1", Argv: tc.argv}, "", Turn{})
			assert.Equal(t, tc.want, got.Argv)
			assert.Equal(t, tc.dropped, got.Dropped)
		})
	}
}

func TestBuildLaunchFallsBackToTheConfiguredCommand(t *testing.T) {
	got := BuildLaunch(Record{Agent: "codex", ConversationID: "x-1"}, "codex --yolo", Turn{})
	assert.Equal(t, []string{"codex", "--yolo", "resume", "x-1"}, got.Argv)
	assert.True(t, got.Fallback)

	got = BuildLaunch(Record{Agent: "claude", ConversationID: "c-1", PermissionMode: "plan"}, "", Turn{})
	assert.Equal(t, []string{"claude", "--permission-mode", "plan", "--resume", "c-1"}, got.Argv)
	assert.True(t, got.Fallback)
}

func TestBuildLaunchCodexUsesTheLatestTurn(t *testing.T) {
	turn := Turn{Model: "gpt-b", Effort: "low"}
	cases := []struct {
		name string
		argv []string
		turn Turn
		want []string
	}{
		{
			name: "launch model and effort replaced",
			argv: []string{"codex", "-m", "gpt-a", "-c", "model_reasoning_effort=xhigh", "-c", "a=b", "--yolo"},
			turn: turn,
			want: []string{"codex", "-c", "a=b", "--yolo", "-m", "gpt-b", "-c", "model_reasoning_effort=low", "resume", "x-1"},
		},
		{
			name: "long and inline spellings replaced",
			argv: []string{"codex", "--model=gpt-a", "--config", "model_reasoning_effort = high", "-c=model_reasoning_effort=high"},
			turn: turn,
			want: []string{"codex", "-m", "gpt-b", "-c", "model_reasoning_effort=low", "resume", "x-1"},
		},
		{
			name: "settings added to a launch without them",
			argv: []string{"codex", "--yolo"},
			turn: turn,
			want: []string{"codex", "--yolo", "-m", "gpt-b", "-c", "model_reasoning_effort=low", "resume", "x-1"},
		},
		{
			name: "effort kept when the turn names none",
			argv: []string{"codex", "-m", "gpt-a", "-c", "model_reasoning_effort=xhigh"},
			turn: Turn{Model: "gpt-b"},
			want: []string{"codex", "-c", "model_reasoning_effort=xhigh", "-m", "gpt-b", "resume", "x-1"},
		},
		{
			name: "launch kept when the turn is unknown",
			argv: []string{"codex", "-m", "gpt-a"},
			want: []string{"codex", "-m", "gpt-a", "resume", "x-1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildLaunch(Record{Agent: "codex", ConversationID: "x-1", Argv: tc.argv}, "codex", tc.turn)
			assert.Equal(t, tc.want, got.Argv)
		})
	}

}

func TestBuildLaunchClaudeUsesTheLatestReplyModel(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		turn Turn
		want []string
	}{
		{
			name: "launch model replaced",
			argv: []string{"claude", "--model", "claude-a", "--verbose"},
			turn: Turn{Model: "claude-b"},
			want: []string{"claude", "--verbose", "--model", "claude-b", "--resume", "c-1"},
		},
		{
			name: "inline spelling replaced",
			argv: []string{"claude", "--model=claude-a"},
			turn: Turn{Model: "claude-b"},
			want: []string{"claude", "--model", "claude-b", "--resume", "c-1"},
		},
		{
			// /model also saves the choice as the default for new
			// sessions, so the default may be another session's model.
			name: "model added to a launch without one",
			argv: []string{"claude"},
			turn: Turn{Model: "claude-b"},
			want: []string{"claude", "--model", "claude-b", "--resume", "c-1"},
		},
		{
			name: "launch kept when no reply names a model",
			argv: []string{"claude", "--model", "claude-a"},
			want: []string{"claude", "--model", "claude-a", "--resume", "c-1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildLaunch(Record{Agent: "claude", ConversationID: "c-1", Argv: tc.argv}, "claude", tc.turn)
			assert.Equal(t, tc.want, got.Argv)
		})
	}
}

// The agent hook finds Codex's subcommand with its own list of flags that
// take a value. If the two lists disagree, the hook can mistake a flag's
// value for the app-server subcommand, or miss it.
func TestCodexValueFlagsMatchTheAgentHookList(t *testing.T) {
	var takingValue []string
	for _, flag := range slices.Sorted(maps.Keys(codexFlags)) {
		if codexFlags[flag].arity != argNone {
			takingValue = append(takingValue, flag)
		}
	}

	assert.Equal(t, takingValue, agentstate.CodexFlagsTakingValue())
}

func TestBuildLaunchKeepsWhatLimitsTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name, agent, argv, want string
		mode                    string
		turn                    Turn
		dropped                 string
		limited                 bool
	}{
		{name: "attached value", agent: "codex", argv: "codex -sread-only -mgpt-5 -ca=b", want: "codex -sread-only -mgpt-5 -ca=b resume x"},
		{name: "tool limits", agent: "claude", argv: "claude --tools Read Grep --restricted hi", want: "claude --tools Read Grep --restricted --resume x"},
		{name: "optional value left out", agent: "claude", argv: "claude --from-pr --tools Read", want: "claude --tools Read --resume x"},
		{
			name: "unknown flag beside automatic mode", agent: "claude", argv: "claude --only-read --permission-mode auto",
			want: "claude --permission-mode default --resume x", dropped: "--only-read --permission-mode", limited: true,
		},
		{name: "unknown flag on an agent that asks", agent: "claude", argv: "claude --only-read", want: "claude --resume x", dropped: "--only-read"},
		{
			name: "unknown flag beside a bypass", agent: "claude", argv: "claude --only-read --dangerously-skip-permissions",
			want: "claude --permission-mode default --resume x", dropped: "--only-read --dangerously-skip-permissions", limited: true,
		},
		{
			name: "unknown flag beside bypass mode", agent: "claude", argv: "claude --only-read --permission-mode=bypassPermissions",
			want: "claude --permission-mode default --resume x", dropped: "--only-read --permission-mode", limited: true,
		},
		{
			name: "unknown flag and a bypass turned on later", agent: "claude", argv: "claude --only-read", mode: "bypassPermissions",
			want: "claude --permission-mode default --resume x", dropped: "--only-read --permission-mode", limited: true,
		},
		{
			name: "unknown flag and a bypass turned off later", agent: "claude", argv: "claude --only-read --dangerously-skip-permissions", mode: "plan",
			want: "claude --permission-mode plan --resume x", dropped: "--only-read --allow-dangerously-skip-permissions", limited: true,
		},
		{
			name: "unknown flag beside agy's bypass", agent: "agy", argv: "agy --only-read --dangerously-skip-permissions",
			want: "agy --conversation x", dropped: "--only-read --dangerously-skip-permissions", limited: true,
		},
		{
			name: "unknown flag beside a sandbox that asks", agent: "codex", argv: "codex --only-read --full-auto",
			turn: Turn{Sandbox: "workspace-write", Approval: "on-request"},
			want: "codex -s workspace-write -a on-request resume x", dropped: "--only-read",
		},
		{
			name: "unknown flag beside no approvals", agent: "codex", argv: "codex --only-read -sread-only -anever",
			want: "codex -sread-only -a on-request resume x", dropped: "--only-read -a", limited: true,
		},
		{
			name: "unknown flag beside no sandbox", agent: "codex", argv: "codex --only-read --yolo",
			want: "codex -s workspace-write -a on-request resume x", dropped: "--only-read --yolo", limited: true,
		},
		{
			name: "unknown flag beside automatic edits", agent: "claude", argv: "claude --only-read --permission-mode acceptEdits",
			want: "claude --permission-mode default --resume x", dropped: "--only-read --permission-mode", limited: true,
		},
		{
			// The Codex config still sets the sandbox and the approvals.
			name: "unknown flag beside trusted hooks", agent: "codex", argv: "codex --only-read --dangerously-bypass-hook-trust",
			want: "codex resume x", dropped: "--only-read --dangerously-bypass-hook-trust", limited: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildLaunch(Record{Agent: tc.agent, ConversationID: "x", PermissionMode: tc.mode, Argv: strings.Fields(tc.argv)}, "", tc.turn)
			assert.Equal(t, tc.want, strings.Join(got.Argv, " "))
			assert.Equal(t, tc.dropped, strings.Join(got.Dropped, " "))
			assert.Equal(t, tc.limited, got.Limited)
		})
	}
}

func TestBuildLaunchCodexTightensToTheLatestPolicy(t *testing.T) {
	full := Turn{Sandbox: "danger-full-access", Approval: "never"}
	readOnly := Turn{Sandbox: "read-only", Approval: "on-request"}
	untrusted := Turn{Sandbox: "workspace-write", Approval: "untrusted"}
	automatic := Turn{Sandbox: "workspace-write", Approval: "on-request", Reviewer: "auto_review"}
	manual := Turn{Sandbox: "workspace-write", Approval: "on-request", Reviewer: "user"}
	for _, tc := range []struct {
		name, argv string
		turn       Turn
		want       string
	}{
		{"bypass turned off", "codex --yolo --search", readOnly, "codex --search -s read-only -a on-request resume x"},
		{"bypass still on", "codex --yolo", full, "codex --yolo resume x"},
		{"bypass replaced by rules for single actions", "codex --yolo", Turn{Sandbox: "danger-full-access", Approval: "on-request"}, "codex -s danger-full-access -a on-request resume x"},
		// The latest turn in the log can be from before this launch.
		{"a turn that allows more", "codex -s read-only -a on-request", full, "codex -s read-only -a on-request resume x"},
		{"a turn that allows more than a short form", "codex --full-auto", full, "codex -s workspace-write -a on-request resume x"},
		{"a built-in profile replaced", `codex -cdefault_permissions=":danger-full-access"`, readOnly, "codex -s read-only resume x"},
		{"a profile of the person's own", `codex -c default_permissions="mine"`, readOnly, `codex -c default_permissions="mine" resume x`},
		{"a reviewer from the command line replaced", `codex -c approvals_reviewer="auto_review"`, manual, "codex -c approvals_reviewer=user resume x"},
		{"flags replaced in every form", "codex -sdanger-full-access --ask-for-approval=never", readOnly, "codex -s read-only -a on-request resume x"},
		{"config overrides replaced in every form", "codex -csandbox_mode=\"danger-full-access\" -c approval_policy=never -c x=1", readOnly, "codex -c x=1 -s read-only -a on-request resume x"},
		{"policy without a flag value", "codex --yolo", Turn{Sandbox: "workspace-write"}, "codex -s workspace-write -a on-request resume x"},
		{"approval kept when unknown", "codex -s danger-full-access -a untrusted", Turn{Sandbox: "read-only"}, "codex -s read-only --ask-for-approval untrusted resume x"},
		// An added -s would replace a permission profile from the Codex config.
		{"only approvals", "codex -a never", readOnly, "codex -a on-request resume x"},
		// In an untrusted folder Codex asks for each command. An added -a ends that.
		{"only a sandbox", "codex -s danger-full-access", untrusted, "codex -s workspace-write resume x"},
		{"a retired approval value", "codex -a untrusted", untrusted, "codex -a untrusted resume x"},
		{"a retired value that the conversation lacks", "codex -a untrusted", full, "codex --ask-for-approval untrusted resume x"},
		{"automatic review still on", "codex --approve-for-me", automatic, "codex --approve-for-me resume x"},
		{"automatic review turned off", "codex --approve-for-me", manual, "codex -s workspace-write -a on-request -c approvals_reviewer=user resume x"},
		{"automatic review restricted later", "codex --approve-for-me", readOnly, "codex -s read-only -a on-request resume x"},
		{"the config decides", "codex --search", readOnly, "codex --search resume x"},
		{"a retired value in an unknown turn", "codex --ask-for-approval=on-failure", Turn{}, "codex -a on-request resume x"},
		{"a value for one kind of failure", "codex -a on-failure", Turn{Sandbox: "read-only"}, "codex -a on-request resume x"},
		{"a looser value after the strict one", "codex -c sandbox_mode=read-only -c approval_policy=on-request -c sandbox_mode=danger-full-access -a never", readOnly, "codex -s read-only -a on-request resume x"},
		{"unknown turn", "codex --yolo resume --all --include-non-interactive", Turn{}, "codex --yolo resume x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildLaunch(Record{Agent: "codex", ConversationID: "x", Argv: strings.Fields(tc.argv)}, "", tc.turn)
			assert.Equal(t, tc.want, strings.Join(got.Argv, " "))
		})
	}
}

func TestCodexConfigValueIsReadAsCodexReadsIt(t *testing.T) {
	for _, value := range []string{"never", `"never"`, "\t'never' ", `"""never"""`, `"\u006eever" # note`} {
		group := flagGroup{name: "-c", tokens: []string{"-c", "approval_policy=" + value}}
		assert.True(t, group.permissive(), "%q", value)
	}
}
