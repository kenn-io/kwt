package tmux

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
)

type realWorkspaceSessionsFixture struct {
	ctx        context.Context
	tempDir    string
	workspace  string
	session    string
	generation string
	servers    serverCommands
	sessions   *WorkspaceSessions
}

func newRealWorkspaceSessionsFixture(t *testing.T) *realWorkspaceSessionsFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux is unavailable on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	tempDir, err := os.MkdirTemp("/tmp", "kwt-sessions-")
	require.NoError(t, err)
	workspace, err := os.MkdirTemp("/tmp", "kwt-workspace-")
	require.NoError(t, err)
	servers := newServerCommands(WorkspaceSessionsOptions{
		Command:              "tmux",
		KWTServerTempDir:     tempDir,
		DefaultServerTempDir: tempDir,
	})
	fixture := &realWorkspaceSessionsFixture{
		ctx:        t.Context(),
		tempDir:    tempDir,
		workspace:  workspace,
		session:    "kwt-wt-integration-main-01234567",
		generation: resolverTestGeneration,
		servers:    servers,
		sessions: NewWorkspaceSessions(WorkspaceSessionsOptions{
			Command:              "tmux",
			KWTServerTempDir:     tempDir,
			DefaultServerTempDir: tempDir,
		}),
	}
	t.Cleanup(func() {
		// Test contexts are canceled before cleanup runs.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = fixture.servers.kwtServer().RunCommandContext(cleanupCtx, "kill-server")
		_ = fixture.servers.defaultServer().RunCommandContext(cleanupCtx, "kill-server")
		require.NoError(t, os.RemoveAll(workspace))
		require.NoError(t, os.RemoveAll(tempDir))
	})
	return fixture
}

func (f *realWorkspaceSessionsFixture) request() WorkspaceEndpointRequest {
	return WorkspaceEndpointRequest{
		SessionName:         f.session,
		WorkspacePath:       f.workspace,
		WorkspaceGeneration: f.generation,
	}
}

func (f *realWorkspaceSessionsFixture) createMatching(
	t *testing.T,
	command *TmuxCommand,
) {
	t.Helper()
	require.NoError(t, NewWorkspaceRunner(command, nil).EnsureWithGeneration(
		f.ctx,
		f.session,
		f.workspace,
		f.generation,
		BlankLayout(),
	))
}

func TestWorkspaceSessionsCreateOnlyOnKWTServer(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)

	got, err := fixture.sessions.EstablishWithGeneration(
		fixture.ctx,
		fixture.session,
		fixture.workspace,
		fixture.generation,
		BlankLayout(),
	)

	require.NoError(t, err)
	assert.Equal(t, KWTServerSocketName, got.SocketName)
	assert.True(t, fixture.servers.kwtServer().HasSession(fixture.session))
	assert.False(t, fixture.servers.defaultServer().HasSession(fixture.session))
}

func TestCreateFromSkeletonOnAServerRemovesOnlyItsOwnSession(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	command := fixture.servers.kwtServer()
	runner := NewWorkspaceRunner(command, nil)
	create := func(build func(ctx context.Context) error) error {
		return runner.CreateFromSkeleton(fixture.ctx, fixture.session, fixture.workspace, fixture.generation, "tok",
			func(ctx context.Context, _ string) error { return build(ctx) })
	}

	err := create(func(context.Context) error {
		require.True(t, command.HasSession(fixture.session))
		return errors.New("layout failed")
	})

	require.ErrorContains(t, err, "layout failed")
	assert.False(t, command.HasSession(fixture.session), "the partial session is removed")

	// Someone replaces the session while the build runs.
	err = create(func(ctx context.Context) error {
		target := "=" + fixture.session
		require.NoError(t, command.RunCommandContext(ctx, "new-session", "-d", "-s", "keep-server"))
		require.NoError(t, command.RunCommandContext(ctx, "kill-session", "-t", target))
		require.NoError(t, command.RunCommandContext(ctx, "new-session", "-d", "-s", fixture.session))
		return errors.New("layout failed")
	})

	require.ErrorContains(t, err, "layout failed")
	assert.True(t, command.HasSession(fixture.session), "a replacement without the token stays")
}

func TestDirectoryWorkspaceColdStart(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.session = DirWorkspaceSessionName("notes", fixture.workspace)
	fixture.generation = ""
	requests := []WorkspaceEndpointRequest{fixture.request()}

	// Neither socket exists yet: inventory must report a stopped workspace
	// without requiring a throwaway session to bootstrap the server.
	before, err := fixture.sessions.ResolveAll(fixture.ctx, requests)
	require.NoError(t, err)
	require.Len(t, before, 1)
	assert.False(t, before[0].Live)
	for _, command := range []*TmuxCommand{
		fixture.servers.kwtServer(), fixture.servers.defaultServer(),
	} {
		details, err := command.ListSessionsDetailed()
		require.NoError(t, err)
		assert.Empty(t, details)
	}

	endpoint, err := fixture.sessions.Establish(
		fixture.ctx, fixture.session, fixture.workspace, BlankLayout(),
	)
	require.NoError(t, err)
	after, err := fixture.sessions.ResolveAll(fixture.ctx, requests)
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.True(t, after[0].Live)
	assert.Equal(t, endpoint, after[0].Endpoint)

	// Opening again reuses the established session.
	again, err := fixture.sessions.Establish(
		fixture.ctx, fixture.session, fixture.workspace, BlankLayout(),
	)
	require.NoError(t, err)
	assert.Equal(t, endpoint, again)
	names, err := fixture.servers.kwtServer().ListSessions()
	require.NoError(t, err)
	assert.Equal(t, []string{fixture.session}, names)
}

func TestWorkspaceSessionsKillSucceedsWhenCapturedSessionAlreadyExited(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.kwtServer())
	endpoint := SessionEndpoint{
		SessionName: fixture.session,
		SocketName:  KWTServerSocketName,
	}
	require.NoError(t, fixture.servers.kwtServer().KillSession(fixture.session))

	err := fixture.sessions.Kill(endpoint)

	require.NoError(t, err)
}

func TestCommandsThatReachAnExitingServer(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	command := fixture.servers.kwtServer()
	socket := filepath.Join(fixture.tempDir, fmt.Sprintf("tmux-%d", os.Getuid()), KWTServerSocketName)
	require.NoError(t, os.Mkdir(filepath.Dir(socket), 0o700))
	// Stand in for a server whose last session just ended: its socket goes
	// away and the waiting client's connection closes without an answer.
	exitOnNextCommand := func() {
		var config net.ListenConfig
		listener, err := config.Listen(fixture.ctx, "unix", socket)
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := listener.Accept()
			_ = listener.Close()
			if err == nil {
				_ = conn.Close()
			}
		}()
		t.Cleanup(func() {
			_ = listener.Close()
			<-done
		})
	}

	exitOnNextCommand()
	exists, err := command.HasSessionContext(fixture.ctx, fixture.session)
	require.NoError(t, err)
	assert.False(t, exists)

	exitOnNextCommand()
	_, err = runSessionCreate(fixture.ctx, command, []string{"new-session", "-d", "-s", fixture.session})
	require.NoError(t, err)
	assert.True(t, command.HasSession(fixture.session))
}

func TestWorkspaceSessionsKillMatchingLeavesReplacementGeneration(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.kwtServer())
	// Keep the server alive while replacing its workspace session. Killing its
	// last session would race server shutdown against the replacement.
	require.NoError(t, fixture.servers.kwtServer().RunCommandContext(
		fixture.ctx, "new-session", "-d", "-s", "keep-server",
	))
	request := fixture.request()
	endpoints, err := fixture.sessions.LiveEndpoints(fixture.ctx, request)
	require.NoError(t, err)
	require.Len(t, endpoints, 1)
	require.NoError(t, fixture.servers.kwtServer().KillSession(fixture.session))
	replacementGeneration := "fedcba9876543210fedcba9876543210"
	require.NoError(t, NewWorkspaceRunner(
		fixture.servers.kwtServer(), nil,
	).EnsureWithGeneration(
		fixture.ctx,
		fixture.session,
		fixture.workspace,
		replacementGeneration,
		BlankLayout(),
	))

	err = fixture.sessions.KillMatching(fixture.ctx, endpoints[0], request)

	require.Error(t, err)
	assert.ErrorContains(t, err, "different worktree generation")
	assert.True(t, fixture.servers.kwtServer().HasSession(fixture.session))
}

func TestWorkspaceSessionsKillMatchingTerminatesExactMatchingSession(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.session = `kwt-wt-topic;'"-01234567`
	fixture.createMatching(t, fixture.servers.kwtServer())
	request := fixture.request()
	endpoints, err := fixture.sessions.LiveEndpoints(fixture.ctx, request)
	require.NoError(t, err)
	require.Len(t, endpoints, 1)

	err = fixture.sessions.KillMatching(fixture.ctx, endpoints[0], request)

	require.NoError(t, err)
	assert.False(t, fixture.servers.kwtServer().HasSession(fixture.session))
}

func TestWorkspaceSessionsAdoptVerifiedDefaultServerSession(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.defaultServer())

	got, err := fixture.sessions.EstablishWithGeneration(
		fixture.ctx,
		fixture.session,
		fixture.workspace,
		fixture.generation,
		BlankLayout(),
	)

	require.NoError(t, err)
	assert.Empty(t, got.SocketName)
	assert.True(t, fixture.servers.defaultServer().HasSession(fixture.session))
	assert.False(t, fixture.servers.kwtServer().HasSession(fixture.session))
}

func TestWorkspaceSessionsPreferKWTServerWhenBothAreValid(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.kwtServer())
	fixture.createMatching(t, fixture.servers.defaultServer())

	got, err := fixture.sessions.Resolve(fixture.ctx, fixture.request())

	require.NoError(t, err)
	assert.Equal(t, KWTServerSocketName, got.Endpoint.SocketName)
	assert.True(t, got.Live)
}

func TestResolveLiveRequiresExactlyOneVerifiedEndpoint(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.kwtServer())
	fixture.createMatching(t, fixture.servers.defaultServer())

	_, err := fixture.sessions.ResolveLive(fixture.ctx, fixture.request())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one live endpoint")
}

func TestWorkspaceSessionsEstablishOnKWTServerAfterAdoptedSessionExits(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.defaultServer())
	inventoryEndpoint, err := fixture.sessions.Resolve(fixture.ctx, fixture.request())
	require.NoError(t, err)
	require.Empty(t, inventoryEndpoint.Endpoint.SocketName)
	require.NoError(t, fixture.servers.defaultServer().KillSessionContext(
		fixture.ctx,
		fixture.session,
	))

	established, err := fixture.sessions.EstablishWithGeneration(
		fixture.ctx,
		fixture.session,
		fixture.workspace,
		fixture.generation,
		BlankLayout(),
	)

	require.NoError(t, err)
	assert.Equal(t, KWTServerSocketName, established.SocketName)
	assert.True(t, fixture.servers.kwtServer().HasSession(fixture.session))
}

func TestWorkspaceSessionsRejectKWTServerMarkerMismatch(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.kwtServer())
	require.NoError(t, fixture.servers.kwtServer().RunCommandContext(
		fixture.ctx,
		"set-option",
		"-t",
		fixture.session,
		workspaceIdentityOption,
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	))

	_, err := fixture.sessions.Resolve(fixture.ctx, fixture.request())

	var safety *SessionSafetyError
	require.ErrorAs(t, err, &safety)
	assert.Contains(t, safety.Error(), "different workspace identity")
}

func TestWorkspaceSessionsFollowAMovedWorktreeButNotACopy(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	const otherGeneration = "fedcba9876543210fedcba9876543210"
	path := func(name string) string { return filepath.Join(fixture.workspace, name) }
	link := func(folder, generation string) {
		admin := path("admin-" + generation)
		require.NoError(t, os.MkdirAll(admin, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(admin, "kwt-generation"), []byte(generation+"\n"), 0o600))
		require.NoError(t, os.MkdirAll(folder, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(folder, ".git"), []byte("gitdir: "+admin+"\n"), 0o600))
	}
	name := func(folder string) string {
		return WorkspaceSessionName(&url.RepositoryInfo{Repository: "repo"}, filepath.Base(folder), folder)
	}
	open := func(folder, generation string) string {
		t.Helper()
		endpoint, err := fixture.sessions.EstablishWithGeneration(fixture.ctx, name(folder), folder, generation, BlankLayout())
		require.NoError(t, err)
		return endpoint.SessionName
	}
	home, moved, copied := path("home"), path("moved"), path("copied")
	link(home, fixture.generation)
	session := open(home, fixture.generation)

	link(copied, fixture.generation)
	assert.Equal(t, name(copied), open(copied, fixture.generation), "a copy must not reach the original's session")
	require.NoError(t, fixture.servers.kwtServer().KillSession(name(copied)))
	require.NoError(t, os.RemoveAll(copied))

	require.NoError(t, os.Rename(home, moved))
	assert.Equal(t, session, open(moved, fixture.generation))
	require.NoError(t, os.Rename(moved, home))
	assert.Equal(t, session, open(home, fixture.generation), "the session follows the worktree back")

	require.NoError(t, os.Rename(home, moved))
	link(home, otherGeneration)
	assert.Equal(t, session, open(moved, fixture.generation), "another worktree now has the old path")
	next, err := fixture.sessions.EstablishWithGeneration(
		fixture.ctx, name(home)+"-next-"+template.ShortHash(home), home, otherGeneration, BlankLayout(),
	)
	require.NoError(t, err)
	assert.NotEqual(t, session, next.SessionName)
}

func TestProtectedWorkspaceStillUsesUniqueSocket(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	socket := ProtectedWorkspaceSocketName(fixture.session, fixture.workspace)
	protected := NewTmuxCommandForSocketInTempDirWithStripNames(
		"tmux",
		socket,
		fixture.tempDir,
		nil,
	)
	t.Cleanup(func() {
		// Test contexts are canceled before cleanup runs.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = protected.RunCommandContext(cleanupCtx, "kill-server")
	})

	require.NoError(t, NewProtectedWorkspaceRunner(protected, nil).Ensure(
		fixture.ctx,
		fixture.session,
		fixture.workspace,
		BlankLayout(),
	))
	assert.True(t, protected.HasSession(fixture.session))
	assert.False(t, fixture.servers.kwtServer().HasSession(fixture.session))
	assert.False(t, fixture.servers.defaultServer().HasSession(fixture.session))
}

func TestWorkspaceSessionsExpectedEstablishmentUsesRetainedBranchSession(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	info, ok := url.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, ok)
	retained := WorkspaceSessionName(info, "feat-58", fixture.workspace)
	current := WorkspaceSessionName(info, "main", fixture.workspace)
	require.NotEqual(t, retained, current)
	fixture.session = retained
	fixture.createMatching(t, fixture.servers.kwtServer())

	got, err := fixture.sessions.EstablishExpectedWithGeneration(
		fixture.ctx,
		current,
		retained,
		fixture.workspace,
		fixture.generation,
		BlankLayout(),
	)

	require.NoError(t, err)
	assert.Equal(t, canonicalEndpoint(retained), got)
	names, err := fixture.servers.kwtServer().ListSessions()
	require.NoError(t, err)
	assert.Equal(t, []string{retained}, names)
}

func TestWorkspaceSessionsExpectedEstablishmentDoesNotReplaceExitedRetainedSession(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	info, ok := url.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, ok)
	retained := WorkspaceSessionName(info, "feat-58", fixture.workspace)
	current := WorkspaceSessionName(info, "main", fixture.workspace)
	fixture.session = retained
	fixture.createMatching(t, fixture.servers.kwtServer())
	// Killing the server's last session shuts the server down, and the
	// resolver's list-sessions call would race that shutdown.
	require.NoError(t, fixture.servers.kwtServer().RunCommandContext(
		fixture.ctx, "new-session", "-d", "-s", "keepalive",
	))
	require.NoError(t, fixture.servers.kwtServer().RunCommandContext(
		fixture.ctx, "kill-session", "-t", "="+retained,
	))
	layoutRan := filepath.Join(fixture.tempDir, "layout-ran")
	layout := models.Layout{
		Name:  "probe",
		Panes: []string{"touch " + layoutRan + "; exec sleep 60"},
	}

	_, err := fixture.sessions.EstablishExpectedWithGeneration(
		fixture.ctx,
		current,
		retained,
		fixture.workspace,
		fixture.generation,
		layout,
	)

	assert.ErrorIs(t, err, ErrWorkspaceSessionChanged)
	for _, command := range []*TmuxCommand{
		fixture.servers.kwtServer(), fixture.servers.defaultServer(),
	} {
		assert.False(t, command.HasSession(current))
		assert.False(t, command.HasSession(retained))
	}
	assert.NoFileExists(t, layoutRan)
}

func TestWorkspaceSessionsExpectedEstablishmentCreatesCurrentBranchSession(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	info, ok := url.CanonicalRepositoryInfo("github.com/acme/widget")
	require.True(t, ok)
	current := WorkspaceSessionName(info, "main", fixture.workspace)

	got, err := fixture.sessions.EstablishExpectedWithGeneration(
		fixture.ctx,
		current,
		current,
		fixture.workspace,
		fixture.generation,
		BlankLayout(),
	)

	require.NoError(t, err)
	assert.Equal(t, canonicalEndpoint(current), got)
	assert.True(t, fixture.servers.kwtServer().HasSession(current))
}

func TestTmuxCommandListWorkspaceSessionsContextReadsMarkers(t *testing.T) {
	fixture := newRealWorkspaceSessionsFixture(t)
	fixture.createMatching(t, fixture.servers.kwtServer())
	require.NoError(t, fixture.servers.kwtServer().RunCommandContext(
		fixture.ctx, "new-session", "-d", "-s", "unmarked-session",
	))

	records, err := fixture.servers.kwtServer().ListWorkspaceSessionsContext(fixture.ctx)

	require.NoError(t, err)
	byName := make(map[string]workspaceSessionRecord, len(records))
	for _, record := range records {
		byName[record.Name] = record
	}
	marked, ok := byName[fixture.session]
	require.True(t, ok)
	assert.True(t, marked.MarkersKnown)
	assert.Equal(t, WorkspacePathIdentity(fixture.workspace), marked.Identity)
	assert.Equal(t, fixture.generation, marked.Generation)

	unmarked, ok := byName["unmarked-session"]
	require.True(t, ok)
	assert.True(t, unmarked.MarkersKnown)
	assert.Empty(t, unmarked.Identity)
	assert.Empty(t, unmarked.Generation)
}
