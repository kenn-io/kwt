//go:build !windows

package ssh

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMasterProcessHelper(t *testing.T) {
	if os.Getenv("KWT_SSH_MASTER_HELPER") == "" {
		t.Skip("helper process for TestKillMastersSparesOtherProcesses")
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestKillMastersSparesOtherProcesses(t *testing.T) {
	if runtime.GOOS == "linux" {
		// The test harness points gopsutil at an empty process table.
		t.Setenv("HOST_PROC", "/proc")
	}
	owned := filepath.Join(t.TempDir(), "c")
	foreign := filepath.Join(t.TempDir(), "c")
	start := func(arguments ...string) (*exec.Cmd, io.Closer) {
		command := exec.CommandContext(t.Context(), os.Args[0],
			append([]string{"-test.run=^TestMasterProcessHelper$", "--"}, arguments...)...)
		command.Env = append(os.Environ(), "KWT_SSH_MASTER_HELPER=1")
		stdin, err := command.StdinPipe()
		require.NoError(t, err)
		stdout, err := command.StdoutPipe()
		require.NoError(t, err)
		require.NoError(t, command.Start())
		_, err = bufio.NewReader(stdout).ReadString('\n')
		require.NoError(t, err)
		return command, stdin
	}
	master, _ := start("-MNf", "-S", filepath.Join(owned, "a.sock"), "--", "build.example.test")
	client, endClient := start("-S", filepath.Join(owned, "a.sock"), "--", "build.example.test")
	other, endOther := start("-MNf", "-S", filepath.Join(foreign, "a.sock"), "--", "build.example.test")

	require.NoError(t, killMasters(t.Context(), owned))

	require.Error(t, master.Wait(), "the owned master is killed")
	require.NoError(t, endClient.Close())
	assert.NoError(t, client.Wait(), "a client of the same socket ends by itself")
	require.NoError(t, endOther.Close())
	assert.NoError(t, other.Wait(), "a master of another daemon ends by itself")
}
