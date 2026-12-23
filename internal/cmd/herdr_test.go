package cmd

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/herdrcore"
)

type fakeHerdrClient struct {
	sessions      []herdrcore.Terminal
	launch        *herdrcore.Terminal
	lists         int
	opts          herdrcore.RunOptions
	listUnmanaged bool
	attached      string
	attachErr     error
	killed        []string
	onKill        func(string) error
	renameErr     error
	renameResult  string
	renameReply   *herdrcore.Terminal
	renameAddress string
	renameID      string
	err           error
	watch         func(context.Context, bool, bool, func([]herdrcore.Terminal) error) error
}

func (f *fakeHerdrClient) Run(ctx context.Context, opts herdrcore.RunOptions) (*herdrcore.Terminal, error) {
	f.opts = opts
	if f.launch != nil {
		return f.launch, f.err
	}
	return &herdrcore.Terminal{Address: "t1", State: "live", Directory: opts.Directory, Labels: map[string]string{"kwt.identifier": opts.Identifier}}, f.err
}
func (f *fakeHerdrClient) List(_ context.Context, all, unmanaged bool) ([]herdrcore.Terminal, error) {
	f.lists++
	f.listUnmanaged = unmanaged
	var sessions []herdrcore.Terminal
	for _, terminal := range f.sessions {
		if all || terminal.State != "finished" {
			sessions = append(sessions, terminal)
		}
	}
	return sessions, f.err
}

func (f *fakeHerdrClient) Watch(ctx context.Context, all, unmanaged bool, changed func([]herdrcore.Terminal) error) error {
	return f.watch(ctx, all, unmanaged, changed)
}

func (f *fakeHerdrClient) Attach(ctx context.Context, address string) error {
	if f.err != nil {
		return f.err
	}
	f.attached = address
	return f.attachErr
}
func (f *fakeHerdrClient) Kill(ctx context.Context, address string) error {
	f.killed = append(f.killed, address)
	if f.onKill != nil {
		return f.onKill(address)
	}
	return f.err
}
func (f *fakeHerdrClient) Rename(ctx context.Context, address, identifier string) (*herdrcore.Terminal, error) {
	f.renameAddress, f.renameID = address, identifier
	if f.renameReply != nil {
		return f.renameReply, f.renameErr
	}
	if f.renameResult != "" {
		identifier = f.renameResult
	}
	return &herdrcore.Terminal{Address: address, Labels: map[string]string{"kwt.identifier": identifier}}, f.renameErr
}

func TestHerdrTerminalSelectors(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, action := range []string{"attach", "rename", "kill"} {
		for _, tc := range []struct {
			name  string
			exact bool
			args  []string
			want  string
		}{
			{"stale", false, []string{"t7"}, ""},
			{"exact", true, []string{"t7"}, "t7"},
			{"pattern", true, []string{"--pattern", "t7"}, "t42"},
			{"finished exact name", true, []string{"build"}, "t7"},
		} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t42", Labels: map[string]string{"kwt.identifier": "build-t70"}}}}
				if tc.exact {
					f.sessions = append(f.sessions, herdrcore.Terminal{Address: "t7", State: "finished", Labels: map[string]string{"kwt.identifier": "build"}})
				}
				if action == "attach" && !tc.exact {
					f.attachErr = errors.New("terminal not found")
				}
				args := append([]string{action}, tc.args...)
				switch action {
				case "rename":
					args = append(args, "--", "new")
				case "kill":
					args = append(args, "--force")
				}
				cmd := newHerdrCommand(f)
				cmd.SetContext(t.Context())
				cmd.SetArgs(args)
				err := cmd.Execute()
				if f.attachErr != nil {
					require.ErrorIs(t, err, f.attachErr)
					assert.Equal(t, "t7", f.attached)
					return
				}
				if tc.want == "" {
					assert.EqualError(t, err, `no matching Core terminal at "t7"; use --pattern to search labels and names`)
					assert.Empty(t, f.attached)
					assert.Empty(t, f.renameAddress)
					assert.Empty(t, f.killed)
					return
				}
				require.NoError(t, err)
				switch action {
				case "attach":
					assert.Equal(t, tc.want, f.attached)
				case "rename":
					assert.Equal(t, tc.want, f.renameAddress)
				case "kill":
					assert.Equal(t, []string{tc.want}, f.killed)
				}
			})
		}
	}
}

func TestHerdrRename(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "auth"}}, {Address: "t2", Labels: map[string]string{"kwt.identifier": "auth-test"}}}}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"rename", "auth-test", "--", "-api"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "t2", f.renameAddress)
	assert.Equal(t, "-api", f.renameID)
	assert.Contains(t, out.String(), "Renamed Core terminal t2 to -api")

	f = &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1"}}}
	cmd = newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"rename", "t1"})
	assert.Error(t, cmd.Execute())
	assert.Empty(t, f.renameAddress)
}

func executeHerdr(t *testing.T, ctx context.Context, client *fakeHerdrClient, input string, args ...string) (string, string, error) {
	t.Helper()
	cmd := newHerdrCommand(client)
	cmd.SilenceUsage = rootCmd.SilenceUsage
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetContext(ctx)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestHerdrRunJSON(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{launch: &herdrcore.Terminal{Address: "t7", Directory: "/repo", Labels: map[string]string{"kwt.identifier": "-dev"}}}
	out, _, err := executeHerdr(t, t.Context(), client, "", "run", "--json", "--id=-dev", "true")
	require.NoError(t, err)
	assert.Equal(t, "-dev", client.opts.Identifier)
	assert.JSONEq(t, `{"address":"t7","identifier":"-dev","cwd":"/repo"}`, out)
	assert.Zero(t, client.lists)
	client.launch = &herdrcore.Terminal{Address: "t10", Directory: "/repo", Labels: map[string]string{"kwt.identifier": " "}}
	out, _, err = executeHerdr(t, t.Context(), client, "", "run", "--json", "--id= ", "true")
	require.NoError(t, err)
	assert.JSONEq(t, `{"address":"t10","identifier":" ","cwd":"/repo"}`, out)
}

func TestHerdrRunJSONNoDetach(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{}
	_, _, err := executeHerdr(t, t.Context(), client, "", "run", "--json", "--no-detach", "true")
	require.Error(t, err)
	assert.Empty(t, client.opts.Command)
}

func TestHerdrRenameJSON(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{renameResult: "applied", sessions: []herdrcore.Terminal{{Address: "t2", Labels: map[string]string{"kwt.identifier": "dev"}}}}
	out, _, err := executeHerdr(t, t.Context(), client, "", "rename", "--json", "dev", "--", "-api")
	require.NoError(t, err)
	assert.JSONEq(t, `{"address":"t2","identifier":"applied"}`, out)
	assert.Equal(t, "t2", client.renameAddress)
	assert.Equal(t, "-api", client.renameID)
	assert.Equal(t, 1, client.lists)
}

func TestHerdrJSONInvalidMutationReplies(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, tc := range []struct {
		name  string
		args  []string
		reply herdrcore.Terminal
	}{
		{"run identifier", []string{"run", "--json", "true"}, herdrcore.Terminal{Address: "t1", Directory: "/repo"}},
		{"run cwd", []string{"run", "--json", "true"}, herdrcore.Terminal{Address: "t1", Labels: map[string]string{"kwt.identifier": "dev"}}},
		{"rename address", []string{"rename", "--json", "t1", "--", "dev"}, herdrcore.Terminal{Address: "t2", Labels: map[string]string{"kwt.identifier": "dev"}}},
		{"rename identifier", []string{"rename", "--json", "t1", "--", "dev"}, herdrcore.Terminal{Address: "t1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1"}}}
			if tc.args[0] == "run" {
				client.launch = &tc.reply
			} else {
				client.renameReply = &tc.reply
			}
			out, _, err := executeHerdr(t, t.Context(), client, "", tc.args...)
			assert.Empty(t, out)
			require.ErrorIs(t, err, herdrcore.ErrOutcomeUncertain)
			assertExitCode(t, err, 4)
		})
	}
}

func TestHerdrKillJSON(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{}
	run := func(input string) (string, string, error) {
		return executeHerdr(t, t.Context(), client, input, "kill", "--all", "--json")
	}
	out, prompt, err := run("")
	require.NoError(t, err)
	assert.JSONEq(t, `[]`, out)
	assert.Empty(t, prompt)
	client.sessions = []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "dev"}}}
	out, prompt, err = run("n\n")
	require.NoError(t, err)
	assert.Contains(t, prompt, "t1 dev")
	assert.Contains(t, prompt, "Continue?")
	assert.JSONEq(t, `[{"address":"t1","identifier":"dev","outcome":"not_attempted"}]`, out)
	out, _, err = run("yes\n")
	require.NoError(t, err)
	assert.JSONEq(t, `[{"address":"t1","identifier":"dev","outcome":"removed"}]`, out)
	assert.Equal(t, []string{"t1"}, client.killed)
}

type stoppedTestError struct{}

func (stoppedTestError) Error() string        { return "refused" }
func (stoppedTestError) Is(target error) bool { return target == herdrcore.ErrTerminalStopped }

func TestHerdrKillJSONPartial(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, tc := range []struct {
		name    string
		cancel  bool
		outcome string
		killed  []string
		failure error
	}{
		{"refusal", false, `"outcome":"failed","error":"refused"`, []string{"t1", "t2"}, errors.New("refused")},
		{"cancel", true, `"outcome":"not_attempted"`, []string{"t1"}, nil},
		{"lost reply", false, `"outcome":"uncertain","error":"` + herdrcore.ErrOutcomeUncertain.Error() + `"`, []string{"t1", "t2"}, herdrcore.ErrOutcomeUncertain},
		{"stopped", false, `"outcome":"failed","stopped":true,"error":"refused"`, []string{"t1", "t2"}, stoppedTestError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1"}, {Address: "t2"}, {Address: "t3"}}}
			client.onKill = func(address string) error {
				if address == "t2" {
					return tc.failure
				}
				if tc.cancel {
					cancel()
				}
				return nil
			}
			out, _, err := executeHerdr(t, ctx, client, "", "kill", "--all", "--force", "--json")
			require.Error(t, err)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
			}
			if errors.Is(tc.failure, herdrcore.ErrOutcomeUncertain) {
				assertExitCode(t, err, 4)
			}
			assert.Equal(t, tc.killed, client.killed)
			assert.JSONEq(t, `[{"address":"t1","identifier":"","outcome":"removed"},
				{"address":"t2","identifier":"",`+tc.outcome+`},
				{"address":"t3","identifier":"","outcome":"not_attempted"}]`, out)
		})
	}
}

func TestHerdrRunWorktreeAndDetach(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	directory := t.TempDir()
	f := &fakeHerdrClient{}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"run", "-w", directory, "--id", "tests", "--context", "build", "--no-detach", "--", "printf hi"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, directory, f.opts.Directory)
	assert.Equal(t, "printf hi", f.opts.Command)
	assert.Equal(t, "tests", f.opts.Identifier)
	assert.Contains(t, f.opts.ProtectedNames, "KWT_GITHUB_TOKEN")
	assert.NotEmpty(t, f.opts.Executable)
	assert.Equal(t, "t1", f.attached)
	assert.Contains(t, out.String(), "t1")
}

func TestHerdrDetachedRunReportsAddressOnlyInAttachHint(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	client := &fakeHerdrClient{}
	cmd := newHerdrCommand(client)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"run", "--id", "fixture", "--", "echo hello"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "Created Core terminal: fixture\n")
	assert.Equal(t, 1, strings.Count(out.String(), "t1"))
	assert.Empty(t, client.attached)
}

func TestHerdrListJSONIsEmptyArray(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"list", "--json"})
	require.NoError(t, cmd.Execute())
	assert.JSONEq(t, `[]`, out.String())
}

func TestHerdrListIncludeUnmanagedJSON(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		wantUnmanaged bool
		wantJSON      string
	}{
		{
			name:          "json output",
			args:          []string{"list", "--json"},
			wantUnmanaged: false,
			wantJSON: `[{"address":"t3","title":"Claude","turn":3,"labels":{},"cwd":"","state":"live","keep":false,"reason":"","created_ms":0,"reported":false,
				"status":{"state":"blocked","kind":"permission","msg":"Approve access","title":"Waiting"},
				"records":{"kwt":{"app":"claude","state":"working","kind":"task","msg":"Running","title":"Build"}}}]`,
		},
		{
			name:          "include unmanaged flag",
			args:          []string{"list", "--include-unmanaged", "--json"},
			wantUnmanaged: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initCommandTestConfig(t, t.TempDir())
			f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{
				Address: "t3", Title: "Claude", Turn: 3, Labels: map[string]string{}, State: "live",
				Status:  &herdrcore.Status{State: "blocked", Kind: "permission", Msg: "Approve access", Title: "Waiting"},
				Records: map[string]herdrcore.Status{"kwt": {App: "claude", State: "working", Kind: "task", Msg: "Running", Title: "Build"}},
			}}}
			cmd := newHerdrCommand(f)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetContext(t.Context())
			cmd.SetArgs(tc.args)
			require.NoError(t, cmd.Execute())
			assert.Equal(t, tc.wantUnmanaged, f.listUnmanaged)
			if tc.wantJSON != "" {
				assert.JSONEq(t, tc.wantJSON, out.String())
			}
		})
	}
}

func TestHerdrKillConfirmationAndAmbiguity(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, tc := range []struct {
		name      string
		args      []string
		input     string
		wantErr   bool
		wantKills int
	}{
		{"cancel", []string{"kill", "t1"}, "n\n", false, 0},
		{"confirm", []string{"kill", "t1"}, "yes\n", false, 1},
		{"ambiguous", []string{"kill", "aut", "--force"}, "", true, 0},
		{"all", []string{"kill", "--all", "--force"}, "", false, 2},
		{"all with pattern", []string{"kill", "--all", "--pattern", "--force"}, "", true, 0},
		{"missing", []string{"kill", "--force"}, "", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "auth"}}, {Address: "t2", Labels: map[string]string{"kwt.identifier": "auth-test"}}}}
			cmd := newHerdrCommand(f)
			cmd.SetContext(t.Context())
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetIn(strings.NewReader(tc.input))
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, f.killed, tc.wantKills)
			if tc.name == "all" {
				assert.False(t, f.listUnmanaged)
			}
		})
	}
}

func TestHerdrAttachPendingOutsideLiveList(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{attachErr: errors.New("launch pending; inspect with hc get t7")}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"attach", "t7"})
	require.ErrorIs(t, cmd.Execute(), f.attachErr)
	assert.Equal(t, "t7", f.attached)
}

func TestHerdrAttachPropagatesFailure(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{err: errors.New("core unavailable")}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"attach", "t1"})
	require.ErrorContains(t, cmd.Execute(), "core unavailable")
	assert.Empty(t, f.attached)
}

func TestHerdrHelperStripsBeforeShell(t *testing.T) {
	t.Setenv("KWT_GITHUB_TOKEN", "fixture-token")
	t.Setenv("CuStOm_ToKeN", "fixture-custom")
	command := herdrShellCommand(t.Context(), "echo fixture", []string{"KWT_GITHUB_TOKEN", "CUSTOM_TOKEN"})
	for _, entry := range command.Env {
		name, _, _ := strings.Cut(entry, "=")
		assert.NotEqual(t, "KWT_GITHUB_TOKEN", strings.ToUpper(name))
		assert.NotEqual(t, "CUSTOM_TOKEN", strings.ToUpper(name))
	}
	output, err := command.Output()
	require.NoError(t, err)
	assert.Equal(t, "fixture", strings.TrimSpace(string(output)))
}

func TestHerdrHelperBypassesConfiguration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	if os.Getenv("KWT_HELPER_TEST_CHILD") == "1" {
		args := []string{"herdr", "_run-command", "--", `printf ran > "$KWT_HELPER_MARKER"`}
		os.Args = append([]string{os.Args[0]}, args...)
		rootCmd.SetArgs(args)
		Execute()
		return
	}
	home := t.TempDir()
	marker := filepath.Join(home, "marker")
	t.Setenv("KWT_HOME", home)
	t.Setenv("KWT_HELPER_MARKER", marker)
	t.Setenv("KWT_HELPER_TEST_CHILD", "1")
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHerdrHelperBypassesConfiguration$")
	output, err := child.CombinedOutput()
	require.NoError(t, err, "%s", output)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "ran", string(data))
	_, err = os.Stat(filepath.Join(home, "config.toml"))
	assert.True(t, os.IsNotExist(err), "helper initialized config: %v", err)
}

func TestHerdrListRejectsConflictingFormats(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	cmd := newHerdrCommand(&fakeHerdrClient{})
	cmd.SetContext(t.Context())
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"list", "--json", "--csv"})
	require.Error(t, cmd.Execute())
}

func runHerdrList(t *testing.T, client herdrClient, flags ...string) string {
	t.Helper()
	cmd := newHerdrCommand(client)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	cmd.SetArgs(append([]string{"list"}, flags...))
	require.NoError(t, cmd.Execute())
	return out.String()
}

func TestHerdrListCSVPreservesDefaultFields(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	fields := []string{"address\t1", "id\t1", "context\t1", "live\tstate", "C:\\work\\new\tproject"}
	f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{
		Address: fields[0], Labels: map[string]string{"kwt.identifier": fields[1], "kwt.context": fields[2]},
		State: fields[3], Directory: fields[4],
	}}}
	for _, flags := range [][]string{{"--csv"}, {"--csv", "--agent-status"}} {
		out := runHerdrList(t, f, flags...)
		rows, err := csv.NewReader(strings.NewReader(out)).ReadAll()
		require.NoError(t, err)
		require.Len(t, rows, 2)
		require.GreaterOrEqual(t, len(rows[1]), len(fields))
		assert.Equal(t, fields, rows[1][:len(fields)])
	}
}

func TestHerdrListEscapesAgentFields(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	message := "quote\"\nline \\n end"
	f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{
		Address: "t1", State: "live", Directory: `C:\work\new`,
		Status: &herdrcore.Status{State: `work\ing`, Kind: "ask\t\"", Msg: message},
	}}}
	for _, flags := range [][]string{{"--agent-status"}, {"--csv", "--agent-status"}} {
		out := runHerdrList(t, f, flags...)
		if len(flags) == 2 {
			rows, err := csv.NewReader(strings.NewReader(out)).ReadAll()
			require.NoError(t, err)
			out = strings.Join(rows[1], " ")
		}
		assert.Contains(t, out, `C:\work\new`)
		assert.Contains(t, out, `work\\ing`)
		assert.Contains(t, out, `ask\t"`)
		assert.Contains(t, out, `quote"\nline \\n end`)
	}
	out := runHerdrList(t, f, "--json")
	var terminals []herdrcore.Terminal
	require.NoError(t, json.Unmarshal([]byte(out), &terminals))
	require.Equal(t, message, terminals[0].Status.Msg)
}

func TestHerdrListWatchAgentStatus(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	const root = `"status":{"state":"blocked","progress":75}`
	const child = `"records":{"kwt":{"state":"working"}}`
	changes := []string{
		`"status_ms":1,` + root + "," + child,
		`"status_ms":2,` + root + "," + child,
		`"status_ms":2,` + root + `,"records":{"kwt":{"state":"working","progress":0}}`,
		`"status_ms":2,` + root + `,"records":{"kwt":{"state":"working","progress":50}}`,
		`"status_ms":2,` + root + `,"records":{"kwt":{"state":"working","progress":50}}`,
		`"status_ms":2,` + root + `,"records":{"kwt":{"state":"blocked","kind":"permission","msg":"ok?\t\n\u001b[31m"}}`,
		`"status_ms":2,` + root,
		`"status_ms":2`,
	}
	f := &fakeHerdrClient{watch: func(_ context.Context, _, _ bool, changed func([]herdrcore.Terminal) error) error {
		for _, fields := range changes {
			var terminal herdrcore.Terminal
			require.NoError(t, json.Unmarshal([]byte(`{"address":"t7","state":"live","labels":{},"reported":true,`+fields+"}"), &terminal))
			if err := changed([]herdrcore.Terminal{terminal}); err != nil {
				return err
			}
		}
		return nil
	}}
	run := func(flags ...string) string {
		t.Helper()
		cmd := newHerdrCommand(f)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetContext(t.Context())
		cmd.SetArgs(append([]string{"list", "--watch"}, flags...))
		require.NoError(t, cmd.Execute())
		return out.String()
	}
	assert.Equal(t, "address,identifier,context,state,cwd\nt7,,,live,\n", run("--csv"))
	assert.Equal(t, "ADDRESS IDENTIFIER CONTEXT STATE DIRECTORY t7 live", strings.Join(strings.Fields(run()), " "))
	lines := strings.Split(strings.TrimSpace(run("--json")), "\n")
	assert.Contains(t, lines[0], `"status_ms":1`)
	assert.Contains(t, lines[1], `"status_ms":2`)
	assert.Contains(t, lines[2], `"progress":0`)
	assert.Contains(t, lines[3], `"progress":50`)
	assert.Contains(t, lines[4], `"msg":"ok?\t\n\u001b[31m"`)
	assert.Contains(t, lines[6], `"reported":true`)

	const header = "address,identifier,context,state,cwd,source,agent_state,kind,progress,message\n"
	var csv, table strings.Builder
	for _, row := range []string{"kwt,working,,,", "kwt,working,,0,", "kwt,working,,50,", `kwt,blocked,permission,,ok?\t\n\x1b[31m`, "root,blocked,,75,", ",,,,"} {
		csv.WriteString(header + "t7,,,live,," + row + "\n")
		table.WriteString("ADDRESS IDENTIFIER CONTEXT STATE DIRECTORY SOURCE AGENT_STATE KIND PROGRESS MESSAGE t7 live " + strings.ReplaceAll(row, ",", " ") + " ")
	}
	assert.Equal(t, csv.String(), run("--csv", "--agent-status"))
	got := run("--agent-status")
	assert.Equal(t, strings.Fields(table.String()), strings.Fields(got))
	assert.Equal(t, 12, strings.Count(got, "\n"))
}

func TestHerdrListWatchPrintsOnlyChanges(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "one"}, State: "live"}}
	second := []herdrcore.Terminal{{Address: "t1", Labels: map[string]string{"kwt.identifier": "two"}, State: "live"}}
	listed := make(chan struct{})
	f := &fakeHerdrClient{watch: func(ctx context.Context, all, unmanaged bool, changed func([]herdrcore.Terminal) error) error {
		if !all || !unmanaged {
			t.Errorf("Watch flags = %v, %v", all, unmanaged)
		}
		for _, listing := range [][]herdrcore.Terminal{first, first, second} {
			if err := changed(listing); err != nil {
				return err
			}
		}
		close(listed)
		<-ctx.Done()
		return ctx.Err()
	}}
	cmd := newHerdrCommand(f)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage = true
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"list", "--watch", "--json", "--all", "--include-unmanaged"})
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	select {
	case <-listed:
	case err := <-done:
		t.Fatalf("watch exited early: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch listing")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch cancellation")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], `"kwt.identifier":"one"`)
	assert.Contains(t, lines[1], `"kwt.identifier":"two"`)
}

func TestHerdrRunDoesNotAttachOnUnknownOutcome(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{err: errors.New("outcome unknown")}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"run", "--no-detach", "echo hi"})
	require.ErrorContains(t, cmd.Execute(), "outcome unknown")
	assert.Empty(t, f.attached)
}

func TestHerdrAttachRefusesProtectedWorkspace(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	f := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t91", State: "live", Labels: map[string]string{"kwt.managed": "true", "kwt.context": "protected-workspace"}}}}
	cmd := newHerdrCommand(f)
	cmd.SetContext(t.Context())
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"attach", "protected-workspace"})
	require.ErrorContains(t, cmd.Execute(), "pr attach")
	assert.Empty(t, f.attached)
}

func TestHerdrJSONLostReply(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	for _, args := range [][]string{{"run", "--json", "true"}, {"rename", "--json", "t1", "--", "dev"}} {
		t.Run(args[0], func(t *testing.T) {
			client := &fakeHerdrClient{sessions: []herdrcore.Terminal{{Address: "t1"}}}
			lost := herdrcore.ErrOutcomeUncertain
			switch args[0] {
			case "run":
				client.err = lost
			case "rename":
				client.renameErr = lost
			}
			out, _, err := executeHerdr(t, t.Context(), client, "", args...)
			assertExitCode(t, err, 4)
			require.ErrorIs(t, err, lost)
			assert.Empty(t, out)
		})
	}
}

func TestHerdrJSONOutputFailure(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	reader, writer := io.Pipe()
	require.NoError(t, reader.Close())
	mutationErr := errors.New("remove Core terminal t1: refused after terminal stopped")
	cmd := newHerdrCommand(&fakeHerdrClient{
		sessions: []herdrcore.Terminal{{Address: "t1"}},
		onKill:   func(string) error { return mutationErr },
	})
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"kill", "--json", "--force", "t1"})
	cmd.SetOut(writer)
	cmd.SetErr(io.Discard)
	cmd.SilenceUsage = true
	err := cmd.Execute()
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorIs(t, err, mutationErr)
	assertExitCode(t, err, 4)
}

type pipeTestHerdrClient struct {
	fakeHerdrClient
	marker string
}

func (f *pipeTestHerdrClient) Run(ctx context.Context, opts herdrcore.RunOptions) (*herdrcore.Terminal, error) {
	file, err := os.OpenFile(f.marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if _, err := file.WriteString("launched"); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	return f.fakeHerdrClient.Run(ctx, opts)
}

func TestHerdrJSONOutputFailureClosedPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGPIPE is a Unix signal")
	}
	if marker := os.Getenv("KWT_PIPE_TEST_MARKER"); marker != "" {
		initCommandTestConfig(t, os.Getenv("KWT_HOME"))
		cmd := newHerdrCommand(&pipeTestHerdrClient{marker: marker})
		cmd.SetContext(t.Context())
		cmd.SetArgs([]string{"run", "--json", "true"})
		cmd.SilenceUsage = true
		err := cmd.Execute()
		var coded interface{ ExitCode() int }
		if errors.As(err, &coded) {
			os.Exit(coded.ExitCode())
		}
		os.Exit(1)
	}
	for _, merged := range []bool{false, true} {
		t.Run(fmt.Sprintf("merged-stderr-%t", merged), func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "launched")
			reader, writer, err := os.Pipe()
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			defer writer.Close()
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHerdrJSONOutputFailureClosedPipe$")
			child.Env = append(os.Environ(), "KWT_PIPE_TEST_MARKER="+marker, "KWT_HOME="+dir)
			child.Stdout = writer
			var stderr bytes.Buffer
			if merged {
				child.Stderr = writer
			} else {
				child.Stderr = &stderr
			}
			err = child.Run()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", stderr.String())
			assert.Equal(t, 4, exitErr.ExitCode(), "%s", stderr.String())
			if !merged {
				assert.Contains(t, stderr.String(), "write result")
			}
			data, err := os.ReadFile(marker)
			require.NoError(t, err)
			assert.Equal(t, "launched", string(data))
		})
	}
}
