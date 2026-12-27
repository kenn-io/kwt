package workspace

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

const testGeneration = "0123456789abcdef0123456789abcdef"

func coreSessions(socket string) *Sessions {
	cfg := &models.Config{Workspace: models.WorkspaceConfig{Backend: models.WorkspaceBackendHerdrCore, CoreSocket: socket}}
	return New(cfg, tmux.WorkspaceSessionsOptions{})
}

func TestCoreBatchReadsInventoryOnce(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	sessions := coreSessions(fake.Socket())
	dir := t.TempDir()
	live, err := sessions.EstablishWithGeneration(t.Context(), "one", filepath.Join(dir, "one"), testGeneration, tmux.BlankLayout())
	if err != nil {
		t.Fatal(err)
	}
	before := fake.Calls("terminal.list")
	rows, err := sessions.ResolveAllBestEffort(t.Context(), []Request{
		{SessionName: "one", WorkspacePath: filepath.Join(dir, "one"), WorkspaceGeneration: testGeneration},
		{SessionName: "two", WorkspacePath: filepath.Join(dir, "two")},
	})
	if err != nil || len(rows) != 2 || rows[0].Err != nil || rows[1].Err != nil {
		t.Fatalf("batch: %+v, %v", rows, err)
	}
	if calls := fake.Calls("terminal.list") - before; calls != 1 {
		t.Fatalf("inventory calls = %d, want 1", calls)
	}
	if !rows[0].Session.Live || rows[0].Session.Endpoint.Address != live.Address || rows[1].Session.Live || rows[1].Session.Endpoint.SessionName != "two" {
		t.Fatalf("rows: %+v", rows)
	}
}

func TestCoreBatchReportsUnreachableCorePerRow(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	fake.Stop()
	rows, err := coreSessions(fake.Socket()).ResolveAllBestEffort(t.Context(), []Request{{SessionName: "fixture", WorkspacePath: t.TempDir()}})
	if err != nil || len(rows) != 1 || !errors.Is(rows[0].Err, herdrcore.ErrUnavailable) {
		t.Fatalf("unreachable Core: %+v, %v", rows, err)
	}
	if endpoint := rows[0].Session.Endpoint; endpoint.SessionName != "fixture" || !endpoint.IsCore() || endpoint.AttachMode() != models.TmuxAttachNone {
		t.Fatalf("offline endpoint lost its identity: %+v", endpoint)
	}
}

func TestCoreBatchCancellationIsNotPublishedAsRowErrors(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := coreSessions(fake.Socket()).ResolveAllBestEffort(ctx, []Request{{SessionName: "fixture", WorkspacePath: t.TempDir()}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled batch returned %v", err)
	}
}

func TestCoreExpectedSessionMismatchDoesNotLaunch(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	_, err := coreSessions(fake.Socket()).EstablishExpectedWithGeneration(t.Context(), "new-branch", "old-branch", t.TempDir(), testGeneration, models.Layout{Panes: []string{"echo should-not-run"}})
	if !errors.Is(err, ErrSessionChanged) || fake.Calls("terminal.run") != 0 {
		t.Fatalf("mismatch: %v runs=%d", err, fake.Calls("terminal.run"))
	}
}

func TestCoreResolveLiveReportsNotLive(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	if _, err := coreSessions(fake.Socket()).ResolveLive(t.Context(), Request{SessionName: "fixture", WorkspacePath: t.TempDir()}); !errors.Is(err, ErrNotLive) {
		t.Fatalf("expected no live workspace, got %v", err)
	}
}

func TestCoreRejectsMultipaneLayout(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	_, err := coreSessions(fake.Socket()).EstablishWithGeneration(t.Context(), "fixture", t.TempDir(), "", models.Layout{Panes: []string{"a", "b"}})
	if err == nil || fake.Calls("terminal.run") != 0 {
		t.Fatalf("multi-pane layout: %v", err)
	}
}

// Stop authority is the exact address and creation time, not the label: a
// protected terminal without kwt.identifier must remain stoppable.
func TestCoreKillMatchingStopsProtectedTerminalWithoutIdentifier(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	sessions := coreSessions(fake.Socket())
	request := Request{SessionName: "kwt-workspace-pr-32", WorkspacePath: t.TempDir(), WorkspaceGeneration: testGeneration}
	endpoint, err := sessions.EstablishProtected(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	fake.Update(endpoint.Address, func(t *herdrcore.Terminal) { delete(t.Labels, "kwt.identifier") })
	request.Protected = true
	if err := sessions.KillMatching(t.Context(), endpoint, request); err != nil {
		t.Fatal(err)
	}
	if fake.Calls("terminal.kill") != 1 {
		t.Fatal("protected terminal was not stopped")
	}
}

func TestCoreAttachRefusesEndpointFromAnotherRoute(t *testing.T) {
	fake := herdrcore.StartFakeCore(t)
	sessions := coreSessions(fake.Socket())
	endpoint, err := sessions.EstablishWithGeneration(t.Context(), "fixture", t.TempDir(), "", tmux.BlankLayout())
	if err != nil {
		t.Fatal(err)
	}
	endpoint.CoreSocket = filepath.Join(t.TempDir(), "other.sock")
	if _, err := sessions.PrepareResidentAttach(t.Context(), endpoint); err == nil {
		t.Fatal("attached through a Core route other than the configured one")
	}
}

func TestEndpointAttachModes(t *testing.T) {
	for _, tc := range []struct {
		endpoint Endpoint
		want     models.TmuxAttachMode
	}{
		{Endpoint{SessionName: "s", SocketName: "kwt"}, models.TmuxAttachDirect},
		{Endpoint{Runtime: models.WorkspaceBackendHerdrCore, Address: "t1"}, models.TmuxAttachNone},
		{Endpoint{Runtime: models.WorkspaceBackendHerdrCore, Address: "t1", Protected: true}, models.TmuxAttachProtected},
	} {
		if got := tc.endpoint.AttachMode(); got != tc.want {
			t.Errorf("%+v: got %s, want %s", tc.endpoint, got, tc.want)
		}
	}
}
