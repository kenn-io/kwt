package remote

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	"go.kenn.io/kwt/internal/config"
	kwtdaemon "go.kenn.io/kwt/internal/daemon"
	"go.kenn.io/kwt/internal/registry"
)

func TestExecOnArgs(t *testing.T) {
	for _, args := range [][]string{
		{"--on"}, {"--on=", "p:b"}, {"--on=-x", "p:b"}, {"--on", "box"}, {"--on", "box", "p:b", "extra"},
		{"", "--on", "box", "p:b"}, {"--on", "box", "--on=other", "p:b"},
		{"--on", "box", "p"}, {"--on", "box", "p:"}, {"--on", "box", ":b"}, {"--on", "box", "a:b:c"},
		{"--on", "box", "p:b", "--stay"}, {"--temp", "--on=box", "p:b"}, {"--on=box", "-g", "p:b"},
		{"--relative", "--on=box", "p:b"}, {"--on=box", "p:b", "--rev=HEAD"}, {"--on=box", "p:b", "--keep"},
	} {
		_, err := parseExecArgs(execCmd, append(args, "--", "true"))
		require.Error(t, err, "%q", args)
	}
	parsed, err := parseExecArgs(execCmd, []string{"--on=box", "p:feature/one", "--", "echo", "--on"})
	require.NoError(t, err)
	require.Equal(t, []string{"echo", "--on"}, parsed.commandArgs)
	local, err := parseExecArgs(execCmd, []string{"-g", "p:b", "--", "echo"})
	require.NoError(t, err)
	require.True(t, local.global)
}

func TestExecOnHostKeyPolicy(t *testing.T) {
	for _, args := range [][]string{
		{"--on", "box", "--host-key-policy", "review", "p:b", "--", "true"},
		{"--host-key-policy=review", "--on=box", "p:b", "--", "true"},
	} {
		parsed, err := parseExecArgs(execCmd, args)
		require.NoError(t, err)
		require.Equal(t, "review", parsed.hostKeyPolicy)
	}
	for _, args := range [][]string{
		{"--host-key-policy=review", "p:b", "--", "true"},
		{"--on=box", "--host-key-policy=invalid", "p:b", "--", "true"},
	} {
		_, err := parseExecArgs(execCmd, args)
		require.Error(t, err)
	}
}

func TestExecOnRejectsConfigInitFailure(t *testing.T) {
	fake := &fakeSSHLeaseControl{}
	stubShortSSHLease(t, fake)
	oldErr, oldClient := cli.ConfigInitErr, runSSHClientProcess
	t.Cleanup(func() { cli.ConfigInitErr, runSSHClientProcess = oldErr, oldClient })
	cli.ConfigInitErr = errors.New("synthetic config failure")
	calls := 0
	runSSHClientProcess = func(context.Context, string, []string, string, []string, io.Reader, io.Writer, io.Writer) (int, bool, error) {
		calls++
		return 0, true, nil
	}
	cmd, _, _ := sshResolveTestCommand()
	cmd.SetContext(t.Context())
	err := runExec(cmd, []string{"--on", "box", "p:b", "--", "true"})
	require.ErrorIs(t, err, cli.ConfigInitErr)
	require.Zero(t, calls)
}

func TestExecOnLease(t *testing.T) {
	fake := &fakeSSHLeaseControl{}
	stubShortSSHLease(t, fake)
	acquire := acquireSSHLeaseThroughDaemon
	var policy kwt.SSHHostKeyPolicy
	acquireSSHLeaseThroughDaemon = func(ctx context.Context, request kwt.SSHLeaseRequest, callbacks kwtdaemon.OperationCallbacks) (kwtdaemon.SSHLeaseResult, daemonctl.SSHLeaseControl, error) {
		policy = request.HostKeyPolicy
		return acquire(ctx, request, callbacks)
	}
	orig := runSSHClientProcess
	t.Cleanup(func() { runSSHClientProcess = orig })
	calls := 0
	runSSHClientProcess = func(_ context.Context, executable string, args []string, _ string, _ []string, _ io.Reader, _ io.Writer, _ io.Writer) (int, bool, error) {
		calls++
		require.Equal(t, "ssh", executable)
		require.Equal(t, []string{"-S", "/private/control", "box"}, args[:3])
		require.Len(t, args, 4)
		require.True(t, strings.HasPrefix(args[3], "kwt _exec-on "))
		req, err := decodeExecOnRequest(strings.TrimPrefix(args[3], "kwt _exec-on "))
		require.NoError(t, err)
		require.Equal(t, "p", req.Project)
		require.Equal(t, "b", req.Branch)
		require.Equal(t, [][]byte{[]byte("true")}, req.Argv)
		return 127, true, errors.New("missing helper")
	}
	cmd, _, _ := sshResolveTestCommand()
	cmd.SetContext(t.Context())
	err := runExec(cmd, []string{"--on", "box", "p:b", "--", "true"})
	var code *sshClientExitError
	require.ErrorAs(t, err, &code)
	require.Equal(t, 127, code.ExitCode())
	require.Equal(t, 1, calls)
	require.EqualValues(t, 1, fake.releases.Load())
	require.Equal(t, kwt.SSHHostKeyPolicyStrict, policy)
	err = runExec(cmd, []string{"--on", "box", "--host-key-policy", "review", "p:b", "--", "true"})
	require.ErrorAs(t, err, &code)
	require.Equal(t, kwt.SSHHostKeyPolicyReview, policy)
}

func TestExecOnInvalidRequest(t *testing.T) {
	const valid = `{"version":1,"project":"widget","branch":"feature","argv":["Y2F0"]}`
	for _, raw := range []string{
		strings.Replace(valid, "1", "2", 1), strings.Replace(valid, "Y2F0", "", 1),
		strings.Replace(valid, "Y2F0", "YwB0", 1), strings.Replace(valid, `"Y2F0"`, "", 1),
		strings.Replace(valid, "widget", "", 1), strings.Replace(valid, "feature", `bad\u0000ref`, 1),
		strings.Replace(valid, "{", `{"extra":0,`, 1), valid + " {}",
		strings.Replace(valid, `"version":1`, `"version":2,"version":1`, 1),
		strings.Replace(valid, `"version":1`, `"version":2,"verſion":1`, 1),
	} {
		token := base64.RawURLEncoding.EncodeToString([]byte(raw))
		_, err := decodeExecOnRequest(token)
		require.Error(t, err)
		require.NotContains(t, err.Error(), token)
	}
	oversized := strings.Replace(valid, "Y2F0", strings.Repeat("Y2F0", 4097), 1)
	var request execOnRequest
	require.NoError(t, json.Unmarshal([]byte(oversized), &request))
	require.NoError(t, request.validate())
	token := base64.RawURLEncoding.EncodeToString([]byte(oversized))
	require.Greater(t, len(token), execOnMaxToken)
	_, err := decodeExecOnRequest(token)
	require.Error(t, err)
	require.NotContains(t, err.Error(), token)
	cmd, _, _ := sshResolveTestCommand()
	cmd.SetContext(t.Context())
	err = runExec(cmd, []string{"--on", "box", "widget:feature", "--", "echo", strings.Repeat("x", 16385)})
	require.ErrorContains(t, err, "16 KiB")
	_, err = decodeExecOnRequest("!invalid")
	require.Error(t, err)
}

func TestExecOnStartRechecks(t *testing.T) {
	for _, tc := range []string{"review", "duplicate", "expiry", "membership", "swapped checkout", "removed project", "duplicate project"} {
		t.Run(tc, func(t *testing.T) {
			primary, checkout := cmdtest.NewWidgetWorktrees(t)
			home := cmdtest.NewWidgetHome(t, primary)
			t.Setenv("KWT_HOME", home)
			snapshot, err := config.LoadGlobalSnapshot()
			require.NoError(t, err)
			reg, err := registry.NewAt(home)
			require.NoError(t, err)
			expiry := time.Now().Add(time.Hour)
			entry := registry.WorktreeEntry{Repository: "github.com/acme/widget", Branch: "feature", Path: checkout, Generation: cmdtest.EnsureGeneration(t, primary, checkout), ExpiresAt: &expiry}
			if tc == "membership" {
				entry.Repository = ""
			}
			require.NoError(t, reg.Register(&entry))
			target, err := ResolveExecTarget(t.Context(), snapshot, "widget", "feature")
			require.NoError(t, err)
			want := ""
			switch tc {
			case "duplicate project":
				other := cmdtest.NewRepo(t)
				data, readErr := os.ReadFile(filepath.Join(home, "config.toml"))
				require.NoError(t, readErr)
				data = append(data, []byte(fmt.Sprintf("\n[[projects]]\nrepository = \"github.com/other/repo\"\nname = \"widget\"\npath = %q\n", filepath.ToSlash(other)))...)
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), data, 0600))
				want = "ambiguous"
			case "removed project":
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(cmdtest.DaemonConfig), 0600))
				want = "registration"
			case "swapped checkout":
				other := filepath.Join(filepath.Dir(checkout), "other-checkout")
				cmdtest.Git(t, primary, "worktree", "add", "-b", "other", other)
				cmdtest.Git(t, checkout, "switch", "--detach")
				cmdtest.Git(t, other, "switch", "feature")
				tmp := checkout + "-swap"
				require.NoError(t, os.Rename(checkout, tmp))
				require.NoError(t, os.Rename(other, checkout))
				require.NoError(t, os.Rename(tmp, other))
				want = "registration"
			case "membership":
				cmdtest.Git(t, primary, "worktree", "remove", "--force", checkout)
				want = "generation_changed"
			case "review":
				entry.UnreviewedRemoteSource = true
				want = "registry entry changed"
			case "duplicate":
				entry.Path = filepath.Join(filepath.Dir(checkout), "duplicate")
				cmdtest.Git(t, primary, "worktree", "add", "--force", entry.Path, "feature")
				entry.Repository = "github.com/ACME/Widget"
				want = "ambiguous"
			case "expiry":
				past := time.Now().Add(-time.Hour)
				target.entry.ExpiresAt = &past
				entry = target.entry
				want = "expired"
			}
			if tc != "swapped checkout" && tc != "removed project" && tc != "duplicate project" {
				require.NoError(t, reg.Register(&entry))
			}
			started := false
			err = target.start(t.Context(), func(string) error { started = true; return nil })
			require.False(t, started)
			require.ErrorContains(t, err, want)
		})
	}
}

func TestExecOnBareProject(t *testing.T) {
	primary, _ := cmdtest.NewWidgetWorktrees(t)
	bare := filepath.Join(t.TempDir(), "repo.git")
	cmdtest.Git(t, primary, "clone", "--bare", primary, bare)
	checkout := filepath.Join(t.TempDir(), "checkout")
	cmdtest.Git(t, bare, "worktree", "add", checkout, "feature")
	home := cmdtest.NewWidgetHome(t, bare)
	t.Setenv("KWT_HOME", home)
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Branch: "feature", Path: checkout, Generation: cmdtest.EnsureGeneration(t, bare, checkout)}))
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	target, err := ResolveExecTarget(t.Context(), snapshot, "widget", "feature")
	require.NoError(t, err)
	started := false
	require.NoError(t, target.start(t.Context(), func(path string) error { started = true; require.Equal(t, checkout, path); return nil }))
	require.True(t, started)
}

func TestExecOnBareContainerPrimary(t *testing.T) {
	source, _ := cmdtest.NewWidgetWorktrees(t)
	container := t.TempDir()
	bare := filepath.Join(container, ".bare")
	cmdtest.Git(t, source, "clone", "--bare", source, bare)
	main := filepath.Join(container, "main")
	cmdtest.Git(t, bare, "worktree", "add", main, "main")
	checkout := filepath.Join(container, "feature")
	cmdtest.Git(t, bare, "worktree", "add", checkout, "feature")
	home := cmdtest.NewWidgetHome(t, main)
	t.Setenv("KWT_HOME", home)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: checkout, Branch: "feature", Generation: cmdtest.EnsureGeneration(t, bare, checkout)}))
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	target, err := ResolveExecTarget(t.Context(), snapshot, "widget", "feature")
	require.NoError(t, err)
	require.NoError(t, target.start(t.Context(), func(path string) error { require.Equal(t, checkout, path); return nil }))
}
