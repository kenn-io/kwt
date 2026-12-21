package herdrcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coreclient "go.kenn.io/kwt/herdrcore"
)

func startIsolatedCore(t *testing.T, hc, fixture string) {
	t.Helper()
	// A separate short, newly created directory prevents inherited routes or a
	// caller-supplied fixture root from directing cleanup at another server.
	socketDir, err := os.MkdirTemp("/tmp", "kwt-hc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	t.Setenv("HC_SOCKET", filepath.Join(socketDir, "core.sock"))
	t.Setenv("HC_TERMINAL_SOCKET", "")
	session := os.Getenv("KWT_HERDR_TEST_SESSION")
	if session == "" {
		session = "kwt-test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	t.Setenv("HC_SESSION", session)
	t.Setenv("KWT_HERDR_FIXTURE_TOKEN", "synthetic-token")
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "KWT_HOME"} {
		path := filepath.Join(fixture, key)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, path)
	}
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "HC_TERMINAL_ID", "KWT_CONFIG", "BASH_ENV", "ENV", "ZDOTDIR"} {
		t.Setenv(key, "")
	}
	t.Cleanup(func() {
		// The fixture Core belongs to this test, and cleanup must outlive cancellation.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		if receipt := os.Getenv("KWT_HERDR_TEST_CLEANUP_RECEIPT"); receipt != "" {
			if err := os.WriteFile(receipt, []byte(`{"stop_attempted":true}`), 0600); err != nil {
				t.Error(err)
			}
		}
		output, err := exec.CommandContext(ctx, hc, "server", "stop").CombinedOutput()
		if receipt := os.Getenv("KWT_HERDR_TEST_CLEANUP_RECEIPT"); receipt != "" {
			data, _ := json.Marshal(map[string]any{"stop_attempted": true, "stop_ok": err == nil})
			if writeErr := os.WriteFile(receipt, data, 0600); writeErr != nil {
				t.Error(writeErr)
			}
		}
		if err != nil {
			t.Errorf("stop isolated Core: %v: %s", err, output)
		}
	})
	// Start the private server explicitly with a minimal synthetic environment,
	// before a launch client can strip its own credentials.
	start := exec.CommandContext(t.Context(), hc, "server", "start")
	for _, key := range []string{"PATH", "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "KWT_HOME", "HC_SOCKET", "HC_SESSION", "KWT_HERDR_FIXTURE_TOKEN"} {
		start.Env = append(start.Env, key+"="+os.Getenv(key))
	}
	if output, err := start.CombinedOutput(); err != nil {
		t.Fatalf("start isolated Core: %v: %s", err, output)
	}
}

// Opt-in because this starts an isolated Core. Never point it at a personal
// session, account configuration or archive. The caller builds the helper first.
func TestCoreLifecycleIntegration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("lifecycle fixture uses POSIX shell commands")
	}
	binary := os.Getenv("KWT_HERDR_TEST_BINARY")
	if binary == "" {
		t.Skip("set KWT_HERDR_TEST_BINARY to the built kwt binary for isolated Core integration")
	}
	hc, err := exec.LookPath("hc")
	if err != nil {
		t.Skip("hc not installed")
	}
	fixture := os.Getenv("KWT_HERDR_TEST_ROOT")
	if fixture == "" {
		fixture, err = os.MkdirTemp("/tmp", "kwt-core-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	} else if err := os.MkdirAll(fixture, 0700); err != nil {
		t.Fatal(err)
	}
	startIsolatedCore(t, hc, fixture)
	c := NewClient()
	hcCLI := func(args ...string) ([]byte, error) {
		command := exec.CommandContext(t.Context(), hc, args...)
		command.Env = strippedEnvironment(nil)
		return command.CombinedOutput()
	}
	t.Run("native attach", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		socket := os.Getenv("HC_SOCKET")
		client, err := coreclient.Dial(ctx, socket)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		term, err := client.Run(ctx, coreclient.RunOptions{Argv: []string{"sh", "-c", `read value && echo "answer-$((value+1))"; exit 23`}, Directory: fixture})
		if err != nil {
			t.Fatal(err)
		}
		input := make(chan []byte, 1)
		input <- []byte("41\r")
		var output bytes.Buffer
		exit, err := coreclient.Attach(ctx, socket, coreclient.AttachOptions{Address: term.Address, In: input, Out: &output, Size: coreclient.Size{Columns: 80, Rows: 24}})
		if err != nil || exit == nil || exit.ExitCode == nil || *exit.ExitCode != 23 || !strings.Contains(output.String(), "answer-42") {
			t.Fatalf("native attach: exit %+v, output %q, error %v", exit, output.String(), err)
		}
		if err := client.Remove(ctx, term.Address); err != nil {
			t.Fatal(err)
		}
	})
	// Only the server may supply the credential to launched terminals.
	if err := os.Unsetenv("KWT_HERDR_FIXTURE_TOKEN"); err != nil {
		t.Fatal(err)
	}
	// Prove the Core itself holds the synthetic credential: launching without
	// --strip must retain it before the actual stripping assertion below.
	control, err := c.Run(t.Context(), RunOptions{Executable: binary, Directory: fixture, Identifier: "credential-control", Context: "test", Command: `test "$KWT_HERDR_FIXTURE_TOKEN" = synthetic-token`})
	if err != nil {
		t.Fatal(err)
	}
	if output, err := hcCLI("wait", "--json", "--timeout", "15", "--", control.Address); err != nil {
		t.Fatalf("Core did not pass the synthetic credential to the helper: %v: %s", err, output)
	}
	if err := c.Kill(t.Context(), control.Address); err != nil {
		t.Fatal(err)
	}
	completed, err := c.Run(t.Context(), RunOptions{Executable: binary, Directory: fixture, Identifier: "completed", Context: "test", Command: `test -z "${KWT_HERDR_FIXTURE_TOKEN+x}" || exit 42; echo core-fixture-ready; exit 23`, ProtectedNames: []string{"KWT_HERDR_FIXTURE_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	if receipt := os.Getenv("KWT_HERDR_TEST_PROCESS_RECEIPT"); receipt != "" {
		status, err := hcCLI("server", "status", "--json")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(receipt, status, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hcCLI("wait", "--json", "--timeout", "15", "--", completed.Address); err != nil {
		var exited *exec.ExitError
		if !errors.As(err, &exited) || exited.ExitCode() != 23 {
			t.Fatal(err)
		}
	}
	finished, err := c.List(t.Context(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(finished) != 1 || finished[0].State != "finished" || finished[0].ExitCode == nil {
		t.Fatalf("finished command record: %+v", finished)
	}
	if *finished[0].ExitCode != 23 {
		t.Fatalf("finished command exit code: got %d, want 23", *finished[0].ExitCode)
	}
	output, err := hcCLI("read", "--lines", "0", "--", completed.Address)
	if err != nil || !strings.Contains(string(output), "core-fixture-ready") {
		t.Fatalf("finished output %q: %v", output, err)
	}
	if err := c.Kill(t.Context(), completed.Address); err != nil {
		t.Fatal(err)
	}
	terminal, err := c.Run(t.Context(), RunOptions{Executable: binary, Directory: fixture, Identifier: "lifecycle", Context: "test", Command: "sleep 60", ProtectedNames: []string{"KWT_GITHUB_TOKEN", "KWT_FLEET_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_ = c.Kill(ctx, terminal.Address)
	})
	if terminal.Identifier() != "lifecycle" || terminal.Directory != fixture {
		t.Fatalf("launch reply: %+v", terminal)
	}
	sessions, err := c.List(t.Context(), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Address != terminal.Address || sessions[0].Directory != fixture || sessions[0].Identifier() != "lifecycle" {
		t.Fatalf("unexpected terminals: %+v", sessions)
	}
	renamed, err := c.Rename(t.Context(), terminal.Address, "renamed-lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	if renamed.Address != terminal.Address || renamed.Identifier() != "renamed-lifecycle" {
		t.Fatalf("rename reply: %+v", renamed)
	}
	sessions, err = c.List(t.Context(), false, false)
	if err != nil || len(sessions) != 1 || sessions[0].Identifier() != "renamed-lifecycle" || sessions[0].Labels[labelManaged] != "true" || sessions[0].Context() != "test" {
		t.Fatalf("renamed terminal: %+v: %v", sessions, err)
	}
	if err := c.Kill(t.Context(), terminal.Address); err != nil {
		t.Fatal(err)
	}
	sessions, err = c.List(t.Context(), true, false)
	if err != nil || len(sessions) != 0 {
		t.Fatalf("cleanup list %+v: %v", sessions, err)
	}
	automatic, err := c.Run(t.Context(), RunOptions{Executable: binary, Directory: fixture, Identifier: "automatic", Context: "test", Command: "echo complete", AutoCleanup: true})
	if err != nil {
		t.Fatal(err)
	}
	if output, err := hcCLI("wait", "--json", "--timeout", "15", "--", automatic.Address); err != nil && !strings.Contains(string(output), "not_found") {
		t.Fatalf("wait for automatic cleanup: %v: %s", err, output)
	}
	sessions, err = c.List(t.Context(), true, false)
	if err != nil || len(sessions) != 0 {
		t.Fatalf("automatic cleanup list %+v: %v", sessions, err)
	}

	// A workspace on the pinned socket: one launch, its layout command typed
	// once into the stripped login shell, reuse while live, and a fresh
	// terminal after exit. The shell computes its verdict, so the echoed
	// command line, which holds only the arithmetic, can never match it.
	verdict := `if test -z "${KWT_HERDR_FIXTURE_TOKEN+x}"; then echo stripped-$((40+2)); else echo leaked-$((40+2)); fi`
	waitForVerdict := func(address string) string {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			output, err := hcCLI("read", "--lines", "0", "--", address)
			for _, result := range []string{"stripped-42", "leaked-42"} {
				if err == nil && strings.Contains(string(output), result) {
					return result
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("workspace never reported a credential verdict: %v: %s", err, output)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	// Control: a helper told nothing about the fixture credential keeps it,
	// which proves the check can fail.
	leaky := NewCore(os.Getenv("HC_SOCKET"), nil)
	leaky.executable = binary
	controlWorkspace := Workspace{Directory: fixture, Generation: "fedcba9876543210fedcba9876543210", Identifier: "kwt-wt-control", Command: verdict}
	unstripped, err := leaky.Establish(t.Context(), controlWorkspace, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForVerdict(unstripped.Address); got != "leaked-42" {
		t.Fatalf("control workspace reported %q; the credential check cannot fail", got)
	}
	if err := leaky.Stop(t.Context(), controlWorkspace, unstripped.Address, unstripped.CreatedMS); err != nil {
		t.Fatal(err)
	}
	if err := leaky.RemoveFinished(t.Context(), *unstripped); err != nil {
		t.Fatal(err)
	}
	core := NewCore(os.Getenv("HC_SOCKET"), []string{"KWT_HERDR_FIXTURE_TOKEN"})
	core.executable = binary
	w := Workspace{Directory: fixture, Generation: testGeneration, Identifier: "kwt-wt-fixture", Command: verdict}
	first, err := core.Establish(t.Context(), w, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForVerdict(first.Address); got != "stripped-42" {
		t.Fatalf("workspace shell kept the protected credential: %s", got)
	}
	reopened, err := core.Establish(t.Context(), w, "")
	if err != nil || reopened.Address != first.Address {
		t.Fatalf("live workspace not reused: %v %v", reopened, err)
	}
	if err := core.Stop(t.Context(), w, first.Address, first.CreatedMS); err != nil {
		t.Fatal(err)
	}
	second, err := core.Establish(t.Context(), w, "")
	if err != nil || second.Address == first.Address {
		t.Fatalf("finished workspace blocked a new terminal: %v %v", second, err)
	}
	if err := core.Stop(t.Context(), w, second.Address, second.CreatedMS); err != nil {
		t.Fatal(err)
	}
	for _, terminal := range []*Terminal{first, second} {
		if err := core.RemoveFinished(t.Context(), *terminal); err != nil {
			t.Fatal(err)
		}
	}
	if remaining, err := core.List(t.Context()); err != nil || len(remaining) != 0 {
		t.Fatalf("workspace cleanup left %+v: %v", remaining, err)
	}
}

func TestFilteredLabelEvents(t *testing.T) {
	checkFilteredLabelEvents(t, StartFakeCore(t).Socket())
}

func TestFilteredLabelEventsLive(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getenv("KWT_TEST_CORE_LIVE") != "1" {
		t.Skip("set KWT_TEST_CORE_LIVE=1 on Unix to test against herdr-core")
	}
	startIsolatedCore(t, "herdr-core", t.TempDir())
	checkFilteredLabelEvents(t, os.Getenv("HC_SOCKET"))
}

func checkFilteredLabelEvents(t *testing.T, socket string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	control, err := coreclient.Dial(ctx, socket)
	require.NoError(t, err)
	defer control.Close()
	run := func(team string) string {
		t.Helper()
		term, err := control.Run(ctx, coreclient.RunOptions{
			Argv: []string{"sh", "-c", "read value"}, Directory: t.TempDir(),
			Labels: map[string]string{"team": team}, NoParent: true, NoNotify: true,
		})
		require.NoError(t, err)
		return term.Address
	}
	a, b := run("red"), run("blue")
	sub, err := coreclient.Dial(ctx, socket)
	require.NoError(t, err)
	defer sub.Close()
	snapshot, err := sub.Subscribe(ctx, map[string]string{"team": "red"})
	require.NoError(t, err)
	require.Len(t, snapshot.Terminals, 1)
	require.Equal(t, a, snapshot.Terminals[0].Address)

	// Bracket unrelated changes with expected ones so a leak fails without a timer.
	label := func(address, key, value string) {
		t.Helper()
		_, err := control.Label(ctx, address, map[string]string{key: value})
		require.NoError(t, err)
	}
	label(b, "title", "excluded")
	label(a, "title", "included")
	label(b, "team", "red")
	label(a, "team", "blue")
	label(a, "title", "excluded")
	label(b, "title", "included")

	seq := snapshot.Seq
	for _, want := range []struct {
		address, team, title string
		entering             bool
	}{
		{a, "red", "included", false},
		{b, "red", "excluded", true},
		{a, "blue", "included", false},
		{b, "red", "included", false},
	} {
		event, err := sub.Next(ctx)
		require.NoError(t, err)
		require.Greater(t, event.Seq, seq)
		seq = event.Seq
		require.Equal(t, "labels", event.Type)
		require.Equal(t, want.address, event.Terminal)
		var data struct {
			Labels map[string]string    `json:"labels"`
			Record *coreclient.Terminal `json:"record"`
		}
		require.NoError(t, json.Unmarshal(event.Data, &data))
		require.Equal(t, want.team, data.Labels["team"])
		require.Equal(t, want.title, data.Labels["title"])
		if want.entering {
			require.NotNil(t, data.Record)
			require.Equal(t, want.address, data.Record.Address)
			require.Equal(t, data.Labels, data.Record.Labels)
		} else {
			require.Nil(t, data.Record)
		}
	}
}
