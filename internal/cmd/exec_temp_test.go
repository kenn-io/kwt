package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func tempExecCommand(t *testing.T, repo string, args ...string) *exec.Cmd {
	t.Helper()
	return tempExecCommandInRoot(t, repo, cmdtest.NewShortRoot(t), args...)
}

func tempExecCommandInRoot(t *testing.T, repo, tmp string, args ...string) *exec.Cmd {
	t.Helper()
	binary := cmdtest.ToolBinary(t, "./cmd/kwt", "kwt")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, binary, append([]string{"exec", "--temp"}, args...)...)
	command.Dir = repo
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

	repo := cmdtest.NewRepo(t)
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0700))
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0700))
	readme := filepath.Join(repo, "README.md")
	require.NoError(t, os.WriteFile(readme, []byte("my edits"), 0600))
	barrier := t.TempDir()
	sharedTmp := cmdtest.NewShortRoot(t)
	var commands []*exec.Cmd
	for _, variant := range []string{"a", "b"} {
		c := tempExecCommandInRoot(t, repo, sharedTmp, "--", os.Args[0], "-test.run=^TestExecTempConcurrent$")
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
}

func TestExecTempArguments(t *testing.T) {
	for _, flags := range []string{"--temp feature", "--temp -g", "--stay --temp", "--keep", "--rev HEAD", "--temp --rev=", "--temp --rev=-q"} {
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
	repo := cmdtest.NewRepo(t)
	before := cmdtest.GitOutput(t, repo, "worktree", "list", "--porcelain")
	c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempExit$")
	c.Env = append(c.Env, "KWT_TEST_EXIT_42=1")
	out, err := c.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 42, exit.ExitCode(), string(exit.Stderr))
	require.Equal(t, "child stdout", string(out))
	require.Equal(t, before, cmdtest.GitOutput(t, repo, "worktree", "list", "--porcelain"))

	_, err = tempExecCommand(t, repo, "--", "kwt-no-such-program-323").Output()
	require.ErrorAs(t, err, &exit)
	require.Contains(t, string(exit.Stderr), "kwt-no-such-program-323")
	require.Equal(t, before, cmdtest.GitOutput(t, repo, "worktree", "list", "--porcelain"))
}

func TestExecTempKeepRevision(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	first := cmdtest.GitOutput(t, repo, "rev-parse", "HEAD")
	cmdtest.Git(t, repo, "commit", "--allow-empty", "-m", "next")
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
	require.Empty(t, strings.TrimSpace(cmdtest.GitOutput(t, path, "branch", "--show-current")))
}

func TestExecTempPreservesChangedCheckout(t *testing.T) {
	if os.Getenv("KWT_TEST_CHANGE") != "" {
		path, err := os.Getwd()
		require.NoError(t, err)
		if os.Getenv("KWT_TEST_CHANGE") == "branch" {
			cmdtest.Git(t, path, "checkout", "-b", "retained")
		} else {
			cmdtest.Git(t, path, "commit", "--allow-empty", "-m", "keep")
		}
		fmt.Print(path)
		if os.Getenv("KWT_TEST_CHANGE") == "branch" {
			os.Exit(0)
		}
		os.Exit(42)
	}
	repo := cmdtest.NewRepo(t)
	c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempPreservesChangedCheckout$")
	c.Env = append(c.Env, "KWT_TEST_CHANGE=commit")
	out, err := c.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 42, exit.ExitCode())
	require.Contains(t, string(exit.Stderr), "left temporary checkout: "+string(out))

	c = tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempPreservesChangedCheckout$")
	c.Env = append(c.Env, "KWT_TEST_CHANGE=branch")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err = c.Output()
	require.NoError(t, err, stderr.String())
	require.Contains(t, stderr.String(), "left temporary checkout: "+string(out))
}

func TestExecTempGitEnvironment(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	// A Git hook may pass its own checkout and index to kwt.
	c := tempExecCommand(t, repo, "--rev", "HEAD", "--", "git", "rev-parse", "--show-toplevel")
	c.Env = append(c.Env, "GIT_DIR="+filepath.Join(repo, ".git"), "GIT_WORK_TREE="+repo)
	out, err := c.Output()
	require.NoError(t, err)
	path := filepath.FromSlash(strings.TrimSpace(string(out)))
	require.True(t, filepath.IsAbs(path))
	require.NoDirExists(t, path)
}

func TestExecTempCredentialIsolation(t *testing.T) {
	if mode := os.Getenv("KWT_TEST_CREDENTIAL_MODE"); mode != "" {
		result := fmt.Sprintf("%s|%s|%s|%s", os.Getenv("KWT_GITHUB_TOKEN"), os.Getenv("kwt_fleet_token"), os.Getenv("CuStOm_FlEeT"), os.Getenv("ORDINARY_FIXTURE"))
		if mode == "filter" {
			if err := os.WriteFile(os.Getenv("KWT_TEST_FILTER_MARKER"), []byte(result), 0600); err != nil {
				os.Exit(2)
			}
			if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
				os.Exit(2)
			}
		} else {
			fmt.Print(result)
		}
		os.Exit(0)
	}
	repo := cmdtest.NewRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("README.md filter=probe\n"), 0600))
	cmdtest.Git(t, repo, "add", ".gitattributes")
	cmdtest.Git(t, repo, "commit", "-m", "add filter attributes")
	marker := filepath.Join(t.TempDir(), "filter")
	cmdtest.Git(t, repo, "config", "filter.probe.smudge", fmt.Sprintf("KWT_TEST_CREDENTIAL_MODE=filter %q -test.run=^TestExecTempCredentialIsolation$", os.Args[0]))
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[fleet]\ntoken_env = 'CUSTOM_FLEET'\n"), 0600))
	c := tempExecCommand(t, repo, "--", os.Args[0], "-test.run=^TestExecTempCredentialIsolation$")
	c.Env = append(c.Env, "KWT_HOME="+home, "KWT_TEST_CREDENTIAL_MODE=child", "KWT_TEST_FILTER_MARKER="+marker, "KWT_GITHUB_TOKEN=synthetic-github", "kwt_fleet_token=synthetic-fleet", "CuStOm_FlEeT=synthetic-custom", "ORDINARY_FIXTURE=preserved")
	out, err := c.Output()
	require.NoError(t, err, "%s", out)
	require.Equal(t, "|||preserved", string(out))
	require.NoFileExists(t, marker)
}

func TestExecTempUnreadableCredentialPolicy(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[fleet\n"), 0600))
	c := tempExecCommand(t, repo, "--", "git", "--version")
	c.Env = append(c.Env, "KWT_HOME="+home)
	out, err := c.Output()
	require.Error(t, err, "%s", out)
	require.Empty(t, out)
}
