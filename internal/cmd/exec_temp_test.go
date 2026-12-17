package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func tempExecCommand(t *testing.T, repo string, args ...string) *exec.Cmd {
	t.Helper()
	binary := cachedTestToolBinary(t, "./cmd/kwt", "kwt")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, binary, append([]string{"exec", "--temp"}, args...)...)
	command.Dir = repo
	tmp := newShortTUITestRoot(t)
	command.Env = append(os.Environ(), "KWT_HOME="+t.TempDir(), "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
	return command
}

func TestExecTempConcurrent(t *testing.T) {
	if marker := os.Getenv("KWT_TEST_VARIANT"); marker != "" {
		// Both checkouts must be live before either reads its generated file.
		dir := os.Getenv("KWT_TEST_BARRIER")
		require.NoError(t, os.WriteFile("result", []byte(marker), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, marker), nil, 0600))
		require.Eventually(t, func() bool {
			entries, err := os.ReadDir(dir)
			return err == nil && len(entries) == 2
		}, 10*time.Second, 10*time.Millisecond)
		data, err := os.ReadFile("result")
		require.NoError(t, err)
		src, err := os.ReadFile("README.md")
		require.NoError(t, err)
		fmt.Printf("%s: %s", data, src)
		os.Exit(0)
	}

	repo := newTUITestRepo(t)
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0700))
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0700))
	readme := filepath.Join(repo, "README.md")
	require.NoError(t, os.WriteFile(readme, []byte("my edits"), 0600))
	before := runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain")
	barrier := t.TempDir()
	var commands []*exec.Cmd
	for _, variant := range []string{"a", "b"} {
		c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempConcurrent$")
		c.Env = append(c.Env, "KWT_TEST_VARIANT="+variant, "KWT_TEST_BARRIER="+barrier)
		c.Stdout, c.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
		require.NoError(t, c.Start())
		commands = append(commands, c)
	}
	for i, c := range commands {
		if err := c.Wait(); err != nil {
			t.Errorf("variant %d: %v: %s %s", i, err, c.Stderr, c.Stdout)
		} else if want := fmt.Sprintf("%c: # Test Repository\n", 'a'+i); fmt.Sprint(c.Stdout) != want {
			t.Errorf("got stdout %q, want %q", c.Stdout, want)
		}
	}
	require.NoFileExists(t, filepath.Join(repo, "result"))
	data, err := os.ReadFile(readme)
	require.NoError(t, err)
	require.Equal(t, "my edits", string(data))
	require.Equal(t, before, runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain"))
}

func TestExecTempArguments(t *testing.T) {
	for _, flags := range []string{"--temp feature", "--temp -g", "--stay --temp", "--keep", "--rev HEAD", "--temp --rev", "--temp --rev=", "--temp --rev --keep", "--temp --rev=-q"} {
		t.Run(flags, func(t *testing.T) {
			_, err := parseExecArgs(execCmd, append(strings.Fields(flags), "--", "echo"))
			require.Error(t, err)
		})
	}
}

func TestExecTempExit(t *testing.T) {
	if os.Getenv("KWT_TEST_EXIT_42") == "1" {
		fmt.Print("child stdout")
		os.Exit(42)
	}
	repo := newTUITestRepo(t)
	before := runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain")
	c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempExit$")
	c.Env = append(c.Env, "KWT_TEST_EXIT_42=1")
	out, err := c.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 42, exit.ExitCode(), string(exit.Stderr))
	require.Equal(t, "child stdout", string(out))
	require.Equal(t, before, runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain"))

	_, err = tempExecCommand(t, repo, "--", "kwt-no-such-program-323").Output()
	require.ErrorAs(t, err, &exit)
	require.Contains(t, string(exit.Stderr), "kwt-no-such-program-323")
	require.Equal(t, before, runTUITestGitOutput(t, repo, "worktree", "list", "--porcelain"))
}

func TestExecTempKeepRevision(t *testing.T) {
	repo := newTUITestRepo(t)
	first := runTUITestGitOutput(t, repo, "rev-parse", "HEAD")
	runTUITestGit(t, repo, "commit", "--allow-empty", "-m", "next")
	c := tempExecCommand(t, repo, "--keep", "--rev=HEAD~1", "--", "git", "rev-parse", "HEAD", "--show-toplevel")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	require.NoError(t, err, stderr.String())
	oid, path, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	require.True(t, ok)
	require.Equal(t, strings.TrimSpace(first), oid)
	path = filepath.FromSlash(path)
	require.Contains(t, stderr.String(), path)
	require.DirExists(t, path)
	require.Empty(t, strings.TrimSpace(runTUITestGitOutput(t, path, "branch", "--show-current")))
}

func TestExecTempPreservesChangedCheckout(t *testing.T) {
	for _, action := range []string{"commit", "attach", "lock", "replace", "generation", "symlink", "parent"} {
		t.Run(action, func(t *testing.T) {
			if action == "symlink" && runtime.GOOS == "windows" {
				t.Skip("creating symlinks can require privileges")
			}
			repo := newTUITestRepo(t)
			c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempChangeHelper$")
			c.Env = append(c.Env, "KWT_TEST_CHANGE="+action)
			out, err := c.Output()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equalf(t, 42, exit.ExitCode(), "%s %s", out, exit.Stderr)
			path := string(out)
			if action == "parent" {
				require.NoDirExists(t, path)
				require.FileExists(t, filepath.Join(filepath.Dir(path), "extra"))
				require.Contains(t, string(exit.Stderr), "left temporary directory: "+filepath.Dir(path))
				return
			}
			require.Contains(t, string(exit.Stderr), path)
			if action == "symlink" {
				target, err := os.Readlink(path)
				require.NoError(t, err)
				require.Equal(t, path+".old", target)
				require.DirExists(t, target)
				return
			}
			require.DirExists(t, path)
			if action == "attach" {
				require.Equal(t, "kept", strings.TrimSpace(runTUITestGitOutput(t, repo, "branch", "--format=%(refname:short)", "--list", "kept")))
			}
		})
	}
}

func TestExecTempChangeHelper(t *testing.T) {
	action := os.Getenv("KWT_TEST_CHANGE")
	if action == "" {
		return
	}
	path, err := os.Getwd()
	require.NoError(t, err)
	switch action {
	case "commit":
		runTUITestGit(t, path, "commit", "--allow-empty", "-m", "keep")
	case "attach":
		runTUITestGit(t, path, "checkout", "-b", "kept")
	case "lock":
		runTUITestGit(t, path, "worktree", "lock", path)
	case "parent":
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "extra"), nil, 0600))
	case "replace", "symlink":
		require.NoError(t, os.Chdir(filepath.Dir(path)))
		require.NoError(t, os.Rename(path, path+".old"))
		if action == "symlink" {
			require.NoError(t, os.Symlink(path+".old", path))
			break
		}
		require.NoError(t, os.Mkdir(path, 0700))
		require.NoError(t, os.Rename(filepath.Join(path+".old", ".git"), filepath.Join(path, ".git")))
	case "generation":
		dir := strings.TrimSpace(runTUITestGitOutput(t, path, "rev-parse", "--absolute-git-dir"))
		require.NoError(t, os.Remove(filepath.Join(dir, "kwt-generation")))
	}
	fmt.Print(path)
	os.Exit(42)
}

func TestExecTempGitEnvironment(t *testing.T) {
	repo := newTUITestRepo(t)
	// A Git hook may pass its own checkout and index to kwt.
	c := tempExecCommand(t, repo, "--rev", "HEAD", "--", "git", "rev-parse", "--show-toplevel")
	c.Env = append(c.Env, "GIT_DIR="+filepath.Join(repo, ".git"), "GIT_WORK_TREE="+repo)
	out, err := c.Output()
	require.NoError(t, err)
	path := filepath.FromSlash(strings.TrimSpace(string(out)))
	require.True(t, filepath.IsAbs(path))
	require.NoDirExists(t, path)
}
