//go:build !windows

package remote

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/registry"
)

func TestExecOnPeer(t *testing.T) {
	primary, checkout := cmdtest.NewWidgetWorktrees(t)
	home := cmdtest.NewWidgetHome(t, primary)
	configFile, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = configFile.WriteString("\n[fleet]\ntoken_env = 'CUSTOM_FLEET'\n")
	require.NoError(t, err)
	require.NoError(t, configFile.Close())
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Repository: "github.com/acme/widget", Branch: "feature", Path: checkout,
		Generation: cmdtest.EnsureGeneration(t, primary, checkout),
	}))
	bin := t.TempDir()
	self, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(self, filepath.Join(bin, "kwt")))
	control := &fakeSSHLeaseControl{}
	stubShortSSHLease(t, control)
	orig := runSSHClientProcess
	t.Cleanup(func() { runSSHClientProcess = orig })
	runSSHClientProcess = func(ctx context.Context, exe string, args []string, _ string, _ []string, stdin io.Reader, stdout, stderr io.Writer) (int, bool, error) {
		require.Equal(t, "ssh", exe)
		require.Equal(t, []string{"-S", "/private/control", "devbox"}, args[:3])
		// OpenSSH joins all words after the destination for the login shell.
		peer := exec.CommandContext(ctx, "/bin/sh", "-c", strings.Join(args[3:], " "))
		peer.Dir = primary
		peer.Env = append(os.Environ(), "KWT_HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"),
			"KWT_GITHUB_TOKEN=synthetic-github", "KWT_FLEET_TOKEN=synthetic-fleet",
			"CUSTOM_FLEET=synthetic-custom", "ORDINARY_FIXTURE=preserved",
			"GIT_DIR="+filepath.Join(primary, ".git"), "GIT_WORK_TREE="+primary)
		peer.Stdin, peer.Stdout, peer.Stderr = stdin, stdout, stderr
		err := peer.Run()
		if peer.ProcessState == nil {
			return -1, false, err
		}
		return peer.ProcessState.ExitCode(), peer.Process != nil, err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd, stdout, stderr := sshResolveTestCommand()
	cmd.SetContext(ctx)
	data := []byte{0, 1, 255, '\n'}
	cmd.SetIn(bytes.NewReader(data))
	argv := []string{"", "a b", "'quote\"", "$(id)", ";|&", "\xff"}
	args := []string{"--on", "devbox", "widget:feature", "--", "sh", "-c", `cat >stdin.bin; printf '%s|%s|%s|%s|%s|%s' "${KWT_GITHUB_TOKEN-unset}" "${KWT_FLEET_TOKEN-unset}" "${CUSTOM_FLEET-unset}" "${GIT_DIR-unset}" "${GIT_WORK_TREE-unset}" "$ORDINARY_FIXTURE" >env.txt; printf '%s\0' "$@"; exit 17`, "sh"}
	err = runExec(cmd, append(args, argv...))
	var status *sshClientExitError
	require.ErrorAs(t, err, &status, stderr.String())
	require.Equal(t, 17, status.ExitCode(), stderr.String())
	require.Equal(t, strings.Join(argv, "\x00")+"\x00", stdout.String())
	saved, err := os.ReadFile(filepath.Join(checkout, "stdin.bin"))
	require.NoError(t, err)
	require.Equal(t, data, saved)
	env, err := os.ReadFile(filepath.Join(checkout, "env.txt"))
	require.NoError(t, err)
	require.Equal(t, "unset|unset|unset|unset|unset|preserved", string(env))
	require.EqualValues(t, 1, control.releases.Load())

	cmd, _, stderr = sshResolveTestCommand()
	cmd.SetContext(ctx)
	err = runExec(cmd, []string{"--on", "devbox", "widget:feature", "--", "sh", "-c", "kill -TERM $$"})
	require.ErrorAs(t, err, &status, stderr.String())
	require.Equal(t, 143, status.ExitCode(), stderr.String())
	require.EqualValues(t, 2, control.releases.Load())
}

func TestExecOnSkipsUnrelatedRegistryRepositories(t *testing.T) {
	primary, checkout := cmdtest.NewWidgetWorktrees(t)
	home := cmdtest.NewWidgetHome(t, primary)
	t.Setenv("KWT_HOME", home)
	reg, err := registry.NewAt(home)
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: checkout, Branch: "feature", Generation: cmdtest.EnsureGeneration(t, primary, checkout)}))
	var unrelated []string
	for range 5 {
		path := cmdtest.NewRepo(t)
		canonical, err := filepath.EvalSymlinks(path)
		require.NoError(t, err)
		unrelated = append(unrelated, canonical)
		require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: path, Branch: "feature"}))
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shim := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "git.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$PWD\" >> \"$KWT_GIT_LOG\"\nexec \"$KWT_REAL_GIT\" \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0700))
	t.Setenv("KWT_GIT_LOG", logPath)
	t.Setenv("KWT_REAL_GIT", realGit)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	snapshot, err := config.LoadGlobalSnapshot()
	require.NoError(t, err)
	target, err := ResolveExecTarget(t.Context(), snapshot, "widget", "feature")
	require.NoError(t, err)
	require.NoError(t, target.start(t.Context(), func(string) error { return nil }))
	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	for _, path := range unrelated {
		require.NotContains(t, string(log), path+"\n")
	}
}

func TestReviewReportsSymbolicRefFailure(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shim := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = symbolic-ref ]; then exit 128; fi\nexec \"$KWT_REAL_GIT\" \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0700))
	t.Setenv("KWT_REAL_GIT", realGit)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.Error(t, safeguard.RecordOpened(t.Context(), repo, "generation"))
}

func TestExecOnExactCheckoutPaths(t *testing.T) {
	for _, name := range []string{"checkout ", "checkout\t", "checkout\"quote", "checkout\nline", "checkout\r"} {
		t.Run(name, func(t *testing.T) {
			primary, _ := cmdtest.NewWidgetWorktrees(t)
			checkout := filepath.Join(t.TempDir(), name)
			cmdtest.Git(t, primary, "worktree", "add", "-b", "special", checkout)
			home := cmdtest.NewWidgetHome(t, primary)
			t.Setenv("KWT_HOME", home)
			reg, err := registry.New()
			require.NoError(t, err)
			require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: checkout, Branch: "special", Generation: cmdtest.EnsureGeneration(t, primary, checkout)}))
			snapshot, err := config.LoadGlobalSnapshot()
			require.NoError(t, err)
			target, err := ResolveExecTarget(t.Context(), snapshot, "widget", "special")
			require.NoError(t, err)
			require.NoError(t, target.start(t.Context(), func(path string) error { require.Equal(t, checkout, path); return nil }))
		})
	}
}
