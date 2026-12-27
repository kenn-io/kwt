package agents

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/rex"
)

func TestRexListingTreatsAMissingOrStoppedRexAsEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	t.Setenv("REX_SERVER", "")

	listing, err := rexListing(t.Context(), []string{filepath.Join(t.TempDir(), "missing")})
	require.NoError(t, err)
	assert.Equal(t, "not_installed", listing.Status)
	assert.NotNil(t, listing.Sessions, "JSON lists no sessions rather than null")
	assert.NotNil(t, listing.Terminals, "JSON lists no terminals rather than null")

	stopped := filepath.Join(t.TempDir(), "rex")
	require.NoError(t, os.WriteFile(stopped, []byte("#!/bin/sh\nexit 1\n"), 0o700)) //nolint:gosec // Test executable.
	listing, err = rexListing(t.Context(), []string{stopped})
	require.NoError(t, err)
	assert.Equal(t, "not_running", listing.Status)
	assert.NotNil(t, listing.Sessions)
	assert.Empty(t, listing.Sessions)
	assert.Empty(t, listing.Terminals)
}

func TestRexListingTreatsAStoppedServerSocketAsNotRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	// Unix socket paths are short, so use a short directory.
	dir, err := os.MkdirTemp("", "rex")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	missing := filepath.Join(dir, "missing.sock")
	refusing := filepath.Join(dir, "stopped.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: refusing, Net: "unix"})
	require.NoError(t, err)
	listener.SetUnlinkOnClose(false)
	require.NoError(t, listener.Close())

	for _, socket := range []string{missing, refusing} {
		t.Setenv("REX_SERVER", "unix://"+socket)
		listing, err := rexListing(t.Context(), nil)
		require.NoError(t, err, socket)
		assert.Equal(t, "not_running", listing.Status, socket)
		assert.Empty(t, listing.Sessions)
		assert.Empty(t, listing.Terminals)
	}
}

func TestRexListingTreatsAStoppedNetworkServerAsNotRunning(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	t.Setenv("REX_SERVER", "http://"+address)
	listing, err := rexListing(t.Context(), nil)

	require.NoError(t, err)
	assert.Equal(t, "not_running", listing.Status)
}

func TestRexControlValidation(t *testing.T) {
	t.Setenv("REX_SERVER", "")
	for _, id := range []string{"block:01a1", "--help", "window:", "window:a b"} {
		err := runRexControl(t.Context(), id, "", nil, strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "is not a Rex window ID", id)
	}
	for _, id := range []string{"window:01a1", "--help", "session:", "session:a b"} {
		err := runRexControl(t.Context(), "", id, nil, strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "is not a Rex session ID", id)
	}
	err := runRexControl(t.Context(), "", "", nil, strings.NewReader(""), io.Discard)
	require.ErrorContains(t, err, "pass WINDOW_ID or --session")
	err = runRexControl(t.Context(), "window:01a1", "session:01a1", nil, strings.NewReader(""), io.Discard)
	require.ErrorContains(t, err, "not both")
}

func TestRexControlReportsAStoppedServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	dir, err := os.MkdirTemp("", "rex")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("REX_SERVER", "unix://"+filepath.Join(dir, "missing.sock"))

	err = runRexControl(t.Context(), "window:01a1", "", nil, strings.NewReader(""), io.Discard)
	require.ErrorIs(t, err, rex.ErrNotRunning)

	err = runRexControl(t.Context(), "", "session:01a1", nil, strings.NewReader(""), io.Discard)
	require.ErrorIs(t, err, rex.ErrNotRunning)
}

func TestRexNewRefusesAnythingButASessionID(t *testing.T) {
	t.Setenv("REX_SERVER", "")
	for _, id := range []string{"window:01a1", "--help", "session:", "session:a b"} {
		err := runRexNew(t.Context(), rex.NewWindowOptions{SessionID: id}, nil, io.Discard)
		require.ErrorContains(t, err, "is not a Rex session ID", id)
	}
}

func TestRexNewReportsAStoppedServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	dir, err := os.MkdirTemp("", "rex")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("REX_SERVER", "unix://"+filepath.Join(dir, "missing.sock"))

	err = runRexNew(t.Context(), rex.NewWindowOptions{}, nil, io.Discard)
	require.ErrorIs(t, err, rex.ErrNotRunning)
}

func TestRexOneShotValidationAndNotFoundExitCode(t *testing.T) {
	t.Setenv("REX_SERVER", "")

	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{}, []string{"window:1", "name"}, nil, io.Discard), "is not a Rex session ID")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{}, []string{"session:1"}, nil, io.Discard), "SESSION_ID and LABEL")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{sessionID: "session:1"}, []string{"session:1", "name"}, nil, io.Discard), "only be used with --window")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowID: "session:1"}, []string{"name"}, nil, io.Discard), "is not a Rex window ID")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowID: "window:1", sessionID: "bad"}, []string{"name"}, nil, io.Discard), "is not a Rex session ID")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowID: "window:1"}, []string{"a", "b"}, nil, io.Discard), "single positional argument")
	// An empty --window, such as an unset shell variable, must not turn a
	// window rename into a session rename.
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowSet: true}, []string{"session:1", "name"}, nil, io.Discard), "single positional argument")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowSet: true}, []string{"name"}, nil, io.Discard), "is not a Rex window ID")

	require.ErrorContains(t, runRexClose(t.Context(), "session:1", "", false, nil, io.Discard), "is not a Rex window ID")
	require.ErrorContains(t, runRexClose(t.Context(), "window:1", "bad", false, nil, io.Discard), "is not a Rex session ID")
	require.ErrorContains(t, runRexKill(t.Context(), "window:1", false, nil, io.Discard), "is not a Rex session ID")

	for _, target := range []error{rex.ErrSessionNotFound, rex.ErrWindowNotFound} {
		wrapped := wrapRexError(target)
		var coded interface{ ExitCode() int }
		require.ErrorAs(t, wrapped, &coded)
		assert.Equal(t, 3, coded.ExitCode())
	}
	uncertain := wrapRexError(rex.ErrKillOutcomeUncertain)
	var coded interface{ ExitCode() int }
	require.ErrorAs(t, uncertain, &coded)
	assert.Equal(t, 4, coded.ExitCode())
	other := wrapRexError(errors.New("transport dropped"))
	var otherCoded interface{ ExitCode() int }
	assert.False(t, errors.As(other, &otherCoded))
}
