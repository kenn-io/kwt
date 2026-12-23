package tmux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
)

func (f *realWorkspaceSessionsFixture) open(t *testing.T, layout models.Layout) SessionEndpoint {
	t.Helper()
	endpoint, err := f.sessions.EstablishWithGeneration(
		f.ctx, f.session, f.workspace, f.generation, layout,
	)
	require.NoError(t, err)
	return endpoint
}

func (f *realWorkspaceSessionsFixture) output(t *testing.T, args ...string) string {
	t.Helper()
	out, err := f.servers.kwtServer().RunCommandOutputContext(f.ctx, args...)
	require.NoError(t, err)
	return strings.TrimSpace(out)
}

// Only the process that starts the server decides its working directory, so
// a stand-in tmux records where kwt runs it.
func TestKWTServerCommandsRunInKWTHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(root, "home")
	checkout := filepath.Join(root, "checkout")
	require.NoError(t, os.Mkdir(checkout, 0o700))
	fake := filepath.Join(root, "tmux")
	require.NoError(t, os.WriteFile(fake, []byte("#!/bin/sh\npwd -P\n"), 0o700))
	t.Setenv("KWT_HOME", home)
	t.Chdir(checkout)

	command := NewTmuxCommandForSocketWithStripNames(fake, KWTServerSocketName, nil)
	out, err := command.RunCommandOutputContext(t.Context(), "new-session")
	require.NoError(t, err)
	assert.Equal(t, "/", strings.TrimSpace(out), "a missing kwt home must not leave the server in the checkout")

	require.NoError(t, os.Mkdir(home, 0o700))
	out, err = command.RunCommandOutputContext(t.Context(), "new-session")
	require.NoError(t, err)
	assert.Equal(t, home, strings.TrimSpace(out))
}

func TestKWTServerDoesNotKeepCallersRepository(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	t.Setenv("GIT_DIR", "/elsewhere/.git/worktrees/one")
	t.Setenv("GIT_INDEX_FILE", "/elsewhere/.git/worktrees/one/index")

	fixture.open(t, BlankLayout())

	assert.NotContains(t, fixture.output(t, "show-environment", "-g"), "/elsewhere")
}

func TestSessionMasksRepositoryHeldByRunningServer(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	// An older kwt run from a Git alias left GIT_DIR on the server.
	start := exec.CommandContext(fixture.ctx, "tmux", "-L", KWTServerSocketName, "new-session", "-d", "-s", "older")
	start.Env = append(os.Environ(), "TMUX_TMPDIR="+fixture.tempDir, "GIT_DIR=/elsewhere/.git/worktrees/one")
	require.NoError(t, start.Run())
	require.Contains(t, fixture.output(t, "show-environment", "-g"), "GIT_DIR=/elsewhere")

	fixture.open(t, BlankLayout())

	session := strings.Split(fixture.output(t, "show-environment", "-t", "="+fixture.session), "\n")
	assert.Contains(t, session, "-GIT_DIR")
}

func TestWorkspaceReopensWithoutUTF8Locale(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	t.Setenv("LANG", "")
	t.Setenv("LC_CTYPE", "")
	t.Setenv("LC_ALL", "C")
	fixture.session = WorkspaceSessionName(
		&url.RepositoryInfo{Repository: "notes"}, "fix/café-two", fixture.workspace,
	)

	first := fixture.open(t, BlankLayout())

	assert.Equal(t, first, fixture.open(t, BlankLayout()))
	assert.Equal(t, fixture.session, fixture.output(t, "list-sessions", "-F", "#{session_name}"))
}

func TestWorkspaceOpensForBranchWithTmuxFormatCharacters(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.session = WorkspaceSessionName(
		&url.RepositoryInfo{Repository: "issues"}, "fix/#PAY-12", fixture.workspace,
	)

	first := fixture.open(t, BlankLayout())

	assert.Equal(t, first, fixture.open(t, BlankLayout()))
}

func TestRunningSessionNamedBeforeHashNormalizationIsReused(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.session = WorkspaceSessionName(
		&url.RepositoryInfo{Repository: "issues"}, "fix/#123-login", fixture.workspace,
	)
	current := fixture.session
	previous := strings.Replace(current, "-123-login", "#123-login", 1)
	require.NotEqual(t, current, previous)
	fixture.session = previous
	fixture.createMatching(t, fixture.servers.kwtServer())
	fixture.session = current

	assert.Equal(t, previous, fixture.open(t, BlankLayout()).SessionName)
	assert.Equal(t, previous, fixture.output(t, "list-sessions", "-F", "#{session_name}"))
}

func TestLayoutsFitEightPanesInOrder(t *testing.T) {
	for arrange := range ValidArranges() {
		t.Run(arrange, func(t *testing.T) {
			fixture := newRealWorkspaceSessionsFixture(t)

			fixture.open(t, models.Layout{Arrange: arrange, Panes: make([]string, 8)})

			panes := strings.Fields(fixture.output(t, "list-panes", "-t", fixture.session, "-F", "#{pane_id}"))
			require.Len(t, panes, 8)
			assert.True(t, slices.IsSortedFunc(panes, func(a, b string) int {
				left, _ := strconv.Atoi(strings.TrimPrefix(a, "%"))
				right, _ := strconv.Atoi(strings.TrimPrefix(b, "%"))
				return left - right
			}), "panes follow the preset's order: %v", panes)
		})
	}
}

// Attaching resizes the window to the terminal; resize-window does the same
// without one.
func TestMainLayoutsLeaveRoomBesideMainPane(t *testing.T) {
	for _, test := range []struct {
		arrange       string
		width, height int
		format        string
		minimum       int
	}{
		{"main-vertical", 200, 49, "#{pane_width}", 90},
		{"main-vertical", 120, 39, "#{pane_width}", 50},
		{"main-vertical", 100, 39, "#{pane_width}", 40},
		{"main-horizontal", 120, 39, "#{pane_height}", 14},
	} {
		t.Run(fmt.Sprintf("%s %dx%d", test.arrange, test.width, test.height), func(t *testing.T) {
			fixture := newRealWorkspaceSessionsFixture(t)
			fixture.open(t, models.Layout{Arrange: test.arrange, Panes: make([]string, 3)})

			if err := fixture.servers.kwtServer().RunCommandContext(fixture.ctx, "resize-window",
				"-t", fixture.session, "-x", strconv.Itoa(test.width), "-y", strconv.Itoa(test.height)); err != nil {
				t.Skipf("tmux cannot resize a detached window: %v", err)
			}

			for _, size := range strings.Fields(fixture.output(t, "list-panes", "-t", fixture.session, "-F", test.format)) {
				got, err := strconv.Atoi(size)
				require.NoError(t, err)
				assert.GreaterOrEqual(t, got, test.minimum)
			}
		})
	}
}
