package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

type closingSSHResolver struct {
	closed chan struct{}
}

func (r *closingSSHResolver) Resolve(
	context.Context,
	kwt.SSHResolveRequest,
) (kwt.SSHRouteSnapshot, error) {
	return kwt.SSHRouteSnapshot{}, nil
}

func (r *closingSSHResolver) Close(context.Context) error {
	close(r.closed)
	return nil
}

func TestHTTPServerBoundsUnauthenticatedRequests(t *testing.T) {
	server := newHTTPServer(http.NotFoundHandler())

	assert.Positive(t, server.ReadHeaderTimeout)
	assert.Positive(t, server.ReadTimeout)
	assert.Positive(t, server.IdleTimeout)
	assert.Positive(t, server.MaxHeaderBytes)
	assert.LessOrEqual(t, server.MaxHeaderBytes, 64<<10)
}

func TestHostOperationContextSurvivesInitialShutdown(t *testing.T) {
	hostContext, cancelHost := context.WithCancel(t.Context())
	operationContext, cancelOperations := newHostOperationContext(hostContext)
	t.Cleanup(cancelOperations)

	cancelHost()
	select {
	case <-operationContext.Done():
		t.Fatal("operation context canceled with host shutdown signal")
	default:
	}

	cancelOperations()
	select {
	case <-operationContext.Done():
	case <-time.After(time.Second):
		t.Fatal("operation context was not canceled for forced drain")
	}
}

func TestHTTPServerClosesUnauthenticatedStalledBody(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	handler := NewServer(ServerOptions{
		Token:        "secret",
		ExpectedHost: listener.Addr().String(),
	})
	server := newHTTPServer(handler)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(
		conn,
		"POST /api/v1/daemon/shutdown HTTP/1.1\r\nHost: %s\r\nContent-Length: 1024\r\n\r\n",
		listener.Addr().String(),
	)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(httpReadTimeout+time.Second)))
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	buffer := make([]byte, 1)
	_, err = conn.Read(buffer)
	assert.ErrorIs(t, err, io.EOF)
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "127.0.0.1:80" }

func TestShutdownHTTPServerHonorsAbsoluteDrainDeadline(t *testing.T) {
	for _, test := range []struct {
		name        string
		drain       DrainResult
		deadline    time.Duration
		wantElapsed time.Duration
		wantTimeout bool
	}{
		{
			name:        "released reservations use remaining deadline",
			drain:       DrainReleased,
			deadline:    50 * time.Millisecond,
			wantElapsed: 50 * time.Millisecond,
			wantTimeout: true,
		},
		{
			name:        "expired drain forces immediate close",
			drain:       DrainDeadline,
			deadline:    time.Hour,
			wantElapsed: 0,
			wantTimeout: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				listener := newPipeListener()
				started := make(chan struct{})
				canceled := make(chan struct{})
				server := newHTTPServer(http.HandlerFunc(func(
					_ http.ResponseWriter,
					request *http.Request,
				) {
					close(started)
					<-request.Context().Done()
					close(canceled)
				}))
				serveDone := make(chan error, 1)
				go func() { serveDone <- server.Serve(listener) }()
				defer func() {
					_ = server.Close()
					<-serveDone
				}()
				transport := &http.Transport{
					DialContext: listener.DialContext,
					Proxy:       nil,
				}
				client := &http.Client{Transport: transport}
				defer transport.CloseIdleConnections()
				requestDone := make(chan error, 1)
				go func() {
					request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listener.Addr().String(), nil)
					if err != nil {
						requestDone <- err
						return
					}
					response, err := client.Do(request)
					if err == nil {
						err = response.Body.Close()
					}
					requestDone <- err
				}()
				<-started

				before := time.Now()
				err := shutdownHTTPServer(server, before.Add(test.deadline), test.drain)
				assert.Equal(t, test.wantElapsed, time.Since(before))
				if test.wantTimeout {
					assert.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					assert.NoError(t, err)
				}
				<-canceled
				<-requestDone
			})
		})
	}
}

func waitForRuntime(t *testing.T, home string) Observation {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		observation, err := Inspect(t.Context(), RuntimeStore(home), home)
		if err == nil && (observation.State == RuntimeReady ||
			observation.State == RuntimeDraining) {
			return observation
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.FailNow(t, "daemon did not publish a ready runtime")
	return Observation{}
}

func runtimeFiles(t *testing.T, home string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(home, "runtime", "kwt.*.json"))
	require.NoError(t, err)
	return paths
}

func TestServePublishesReadyRuntimeAndRemovesItOnShutdown(t *testing.T) {
	home := t.TempDir()
	sshResolver := &closingSSHResolver{closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			Home:  home,
			Build: Build{Version: "v1.0.0", Revision: "abc"},
			Config: models.DaemonConfig{
				IdleTimeout:      time.Hour,
				AutoRestart:      "newer",
				ReplacementGrace: time.Second,
			},
			Foreground:  true,
			Now:         time.Now,
			SSHResolver: sshResolver,
		})
	}()

	observation := waitForRuntime(t, home)
	assert.Equal(t, RuntimeReady, observation.State)
	assert.Equal(t, home, observation.Status.Home)
	assert.Contains(t, observation.Status.Endpoint, "127.0.0.1:")
	assert.Contains(t, observation.Status.Capabilities, CapabilityOperationStream)
	assert.True(t, slices.IsSorted(observation.Status.Capabilities))

	_, err := observation.Client.Shutdown(t.Context(), "stop")
	require.NoError(t, err)
	require.NoError(t, <-done)
	assert.Empty(t, runtimeFiles(t, home))
	select {
	case <-sshResolver.closed:
	default:
		assert.Fail(t, "SSH lifecycle owner was not closed")
	}
	cancel()
}

func TestServeContinuesWithoutDisposableInventoryCache(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "cache"), []byte("blocked"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			Home:  home,
			Build: Build{Version: "v1.0.0", Revision: "abc"},
			Config: models.DaemonConfig{
				IdleTimeout:      time.Hour,
				AutoRestart:      "newer",
				ReplacementGrace: time.Second,
			},
			Foreground: true,
		})
	}()
	select {
	case err := <-done:
		require.FailNow(t, "daemon stopped for a disposable cache failure", err)
	case <-time.After(100 * time.Millisecond):
	}

	observation := waitForRuntime(t, home)
	result, err := observation.Client.Inventory(t.Context(), kwt.Request{
		View: kwt.ViewProjects, UntrustedConfig: kwt.IgnoreUntrustedConfig,
	})
	require.NoError(t, err)
	assert.Equal(t, kwt.Fresh, result.Freshness)
	result, err = observation.Client.Inventory(t.Context(), kwt.Request{
		View: kwt.ViewDashboard, UntrustedConfig: kwt.IgnoreUntrustedConfig,
	})
	require.NoError(t, err)
	assert.Equal(t, kwt.Fresh, result.Freshness)
	status, err := observation.Client.Status(t.Context())
	require.NoError(t, err)
	require.NotNil(t, status.LastError)
	assert.Contains(t, status.LastError.Message, "inventory cache")

	_, err = observation.Client.Shutdown(t.Context(), "stop")
	require.NoError(t, err)
	require.NoError(t, <-done)
}

func TestServeRedactsInvocationSecretsChangedAfterStartup(t *testing.T) {
	const (
		passwordName  = "KWT_TEST_PASSWORD"
		passwordValue = "request-password-after-start"
		fleetName     = "GHOSTHUB_AUTH"
		fleetValue    = "request-fleet-auth-after-start"
	)
	home := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[fleet]\ntoken_env = \""+fleetName+"\"\n"),
		0o600,
	))
	t.Setenv(passwordName, "")
	t.Setenv(fleetName, "")
	cause := errors.New("credentials " + passwordValue + " and " + fleetValue)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			Home:  home,
			Build: Build{Version: "v1.0.0", Revision: "abc"},
			Config: models.DaemonConfig{
				IdleTimeout: time.Hour, AutoRestart: "newer",
				ReplacementGrace: time.Second,
			},
			Inventory: &fakeInventory{err: cause},
		})
	}()

	observation := waitForRuntime(t, home)
	require.NoError(t, os.Setenv(passwordName, passwordValue))
	require.NoError(t, os.Setenv(fleetName, fleetValue))
	_, err := observation.Client.Inventory(t.Context(), kwt.Request{
		View: kwt.ViewProjects, UntrustedConfig: kwt.IgnoreUntrustedConfig,
	})
	require.Error(t, err)
	_, err = observation.Client.Shutdown(t.Context(), "stop")
	require.NoError(t, err)
	require.NoError(t, <-done)

	logBody, err := os.ReadFile(filepath.Join(home, backgroundLogName))
	require.NoError(t, err)
	assert.NotContains(t, string(logBody), passwordValue)
	assert.NotContains(t, string(logBody), fleetValue)
	assert.Contains(t, string(logBody), "[redacted]")
}

func TestServeRedactsConfiguredFleetTokenWithoutRequestExpansion(t *testing.T) {
	const (
		fleetName  = "GHOSTHUB_AUTH"
		fleetValue = "startup-fleet-auth-value"
	)
	home := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("[fleet]\ntoken_env = \"  "+fleetName+"  \"\n"),
		0o600,
	))
	t.Setenv(fleetName, fleetValue)
	cause := errors.New("removal credential " + fleetValue)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			Home:  home,
			Build: Build{Version: "v1.0.0", Revision: "abc"},
			Config: models.DaemonConfig{
				IdleTimeout: time.Hour, AutoRestart: "newer",
				ReplacementGrace: time.Second,
			},
			Remover: &fakeRemover{err: cause},
		})
	}()

	observation := waitForRuntime(t, home)
	_, err := observation.Client.RemoveWorktree(
		t.Context(),
		kwt.RemovalRequest{Path: "/worktrees/topic"},
	)
	require.Error(t, err)
	_, err = observation.Client.Shutdown(t.Context(), "stop")
	require.NoError(t, err)
	require.NoError(t, <-done)

	logBody, err := os.ReadFile(filepath.Join(home, backgroundLogName))
	require.NoError(t, err)
	assert.NotContains(t, string(logBody), fleetValue)
	assert.Contains(t, string(logBody), "[redacted]")
}

func TestServeRedactsRemovalSecretsChangedAfterStartup(t *testing.T) {
	const (
		secretName  = "KWT_REMOVAL_SECRET"
		secretValue = "removal-secret-after-start"
	)
	home := t.TempDir()
	t.Setenv(secretName, "")
	cause := errors.New("removal credential " + secretValue)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			Home:  home,
			Build: Build{Version: "v1.0.0", Revision: "abc"},
			Config: models.DaemonConfig{
				IdleTimeout: time.Hour, AutoRestart: "newer",
				ReplacementGrace: time.Second,
			},
			Remover: &fakeRemover{err: cause},
		})
	}()

	observation := waitForRuntime(t, home)
	require.NoError(t, os.Setenv(secretName, secretValue))
	_, err := observation.Client.RemoveWorktree(
		t.Context(),
		kwt.RemovalRequest{Path: "/worktrees/topic"},
	)
	require.Error(t, err)
	_, err = observation.Client.Shutdown(t.Context(), "stop")
	require.NoError(t, err)
	require.NoError(t, <-done)

	logBody, err := os.ReadFile(filepath.Join(home, backgroundLogName))
	require.NoError(t, err)
	assert.NotContains(t, string(logBody), secretValue)
	assert.Contains(t, string(logBody), "[redacted]")
}

func TestServeRefusesASecondWritableOwner(t *testing.T) {
	home := t.TempDir()
	store := RuntimeStore(home)
	release, err := store.AcquireOwnerLock(t.Context())
	require.NoError(t, err)
	defer release()

	err = Serve(t.Context(), ServeOptions{
		Home:       home,
		Build:      Build{Version: "v1"},
		Config:     models.DaemonConfig{ReplacementGrace: time.Second},
		Foreground: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "owner")
}

func TestServeDoesNotMisclassifyExpiredCallerContextAsOwnerConflict(t *testing.T) {
	home := t.TempDir()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	err := Serve(ctx, ServeOptions{
		Home:       home,
		Build:      Build{Version: "v1"},
		Config:     models.DaemonConfig{ReplacementGrace: time.Second},
		Foreground: true,
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, service.IsCode(err, service.Conflict))
}

func TestBackgroundServeStopsAfterIdleButForegroundServeDoesNot(t *testing.T) {
	backgroundHome := t.TempDir()
	backgroundDone := make(chan error, 1)
	go func() {
		backgroundDone <- Serve(t.Context(), ServeOptions{
			Home:  backgroundHome,
			Build: Build{Version: "v1"},
			Config: models.DaemonConfig{
				IdleTimeout:      30 * time.Millisecond,
				AutoRestart:      "newer",
				ReplacementGrace: time.Second,
			},
			IdleCheckInterval: 5 * time.Millisecond,
		})
	}()
	select {
	case err := <-backgroundDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "background daemon did not stop after idle timeout")
	}

	foregroundHome := t.TempDir()
	foregroundDone := make(chan error, 1)
	go func() {
		foregroundDone <- Serve(t.Context(), ServeOptions{
			Home:  foregroundHome,
			Build: Build{Version: "v1"},
			Config: models.DaemonConfig{
				IdleTimeout:      30 * time.Millisecond,
				AutoRestart:      "newer",
				ReplacementGrace: time.Second,
			},
			Foreground:        true,
			IdleCheckInterval: 5 * time.Millisecond,
		})
	}()
	observation := waitForRuntime(t, foregroundHome)
	select {
	case err := <-foregroundDone:
		require.FailNow(t, "foreground daemon exited for idle", err)
	case <-time.After(60 * time.Millisecond):
	}
	_, err := observation.Client.Shutdown(t.Context(), "stop")
	require.NoError(t, err)
	require.NoError(t, <-foregroundDone)
}

func TestHostStatusReportsOldestActiveWorkSeconds(t *testing.T) {
	startedAt := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	gate := NewGate(startedAt)
	status := &hostStatus{
		base: Status{
			Service:   ServiceName,
			State:     StateReady,
			StartedAt: startedAt,
		},
		gate: gate,
	}

	assert.Nil(t, status.Status(startedAt.Add(10*time.Second)).OldestActiveWorkSeconds)

	workStarted := startedAt.Add(15 * time.Second)
	release, err := gate.Reserve(ReservationWork, workStarted)
	require.NoError(t, err)
	defer release()

	immediate := status.Status(workStarted)
	require.NotNil(t, immediate.OldestActiveWorkSeconds)
	assert.Equal(t, int64(0), *immediate.OldestActiveWorkSeconds)

	later := status.Status(workStarted.Add(45*time.Second + 900*time.Millisecond))
	require.NotNil(t, later.OldestActiveWorkSeconds)
	assert.Equal(t, int64(45), *later.OldestActiveWorkSeconds)

	release()
	assert.Nil(t, status.Status(workStarted.Add(time.Minute)).OldestActiveWorkSeconds)
}
