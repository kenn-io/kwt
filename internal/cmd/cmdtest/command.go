package cmdtest

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func AssertExitCode(t *testing.T, err error, want int) {
	t.Helper()
	require.Error(t, err)
	var coded interface{ ExitCode() int }
	require.ErrorAs(t, err, &coded)
	assert.Equal(t, want, coded.ExitCode())
}

// TokenProbe writes a shell script that records the kwt tokens it can see.
func TokenProbe(t *testing.T) (script, seen string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script")
	}
	dir := t.TempDir()
	script, seen = filepath.Join(dir, "probe"), filepath.Join(dir, "seen")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho \"[$KWT_GITHUB_TOKEN$CUSTOM_FLEET_TOKEN]\" >> '"+seen+"'\n"), 0700))
	t.Setenv("KWT_GITHUB_TOKEN", "github-secret")
	t.Setenv("CUSTOM_FLEET_TOKEN", "fleet-secret")
	t.Setenv("SHELL", script)
	return script, seen
}

func NewCommand() (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd, stdout, stderr
}

func CaptureStdout(t *testing.T, run func() error) (string, error) {
	t.Helper()
	read, write, err := os.Pipe()
	require.NoError(t, err)
	original := os.Stdout
	os.Stdout = write
	defer func() { os.Stdout = original }()
	runErr := run()
	require.NoError(t, write.Close())
	output, err := io.ReadAll(read)
	require.NoError(t, err)
	return string(output), runErr
}

func MarkFlagsChanged(t *testing.T, cmd *cobra.Command, names ...string) {
	t.Helper()
	for _, name := range names {
		if cmd.Flags().Lookup(name) == nil {
			cmd.Flags().String(name, "", "")
		}
		cmd.Flags().Lookup(name).Changed = true
	}
}

func CompletionValues(completions []string) []string {
	values := make([]string, 0, len(completions))
	for _, completion := range completions {
		value, _, _ := strings.Cut(completion, "\t")
		values = append(values, value)
	}
	return values
}

func AllowRemovalProcesses(context.Context, string) error { return nil }
