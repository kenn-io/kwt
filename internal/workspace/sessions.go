package workspace

import (
	"context"
	"errors"
	"fmt"
	"os/exec"

	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// backend runs workspace terminals on one runtime.
type backend interface {
	Resolve(context.Context, Request) (Session, error)
	ResolveAll(context.Context, []Request) ([]Session, error)
	ResolveAllBestEffort(context.Context, []Request) ([]Resolution, error)
	LiveEndpoints(context.Context, Request) ([]Endpoint, error)
	ResolveLive(context.Context, Request) (Endpoint, error)
	// Establish returns the workspace's live endpoint, creating it with layout
	// when none is live. A non-empty expected session must match first.
	Establish(ctx context.Context, request Request, expected string, layout models.Layout) (Endpoint, error)
	PrepareResidentAttach(context.Context, Endpoint) (*exec.Cmd, error)
	Attach(context.Context, Endpoint) error
	KillMatching(context.Context, Endpoint, Request) error
}

// Sessions resolves and establishes workspaces on the configured backend.
// Attachment and cleanup follow the endpoint's own runtime, so an endpoint
// observed before a backend change still reaches its terminal.
type Sessions struct {
	selected backend
	tmux     tmuxBackend
	core     *coreBackend
}

func New(cfg *models.Config, options tmux.WorkspaceSessionsOptions) *Sessions {
	s := &Sessions{tmux: tmuxBackend{tmux.NewWorkspaceSessions(options)}}
	s.selected = s.tmux
	if cfg != nil && cfg.Workspace.UsesCore() {
		s.core = &coreBackend{
			core:        herdrcore.NewCore(cfg.Workspace.CoreSocket, options.StripNames),
			scratchHome: options.ScratchHome,
		}
		s.selected = s.core
	}
	return s
}

// ValidateLayout rejects layouts the configured backend cannot build.
func ValidateLayout(cfg *models.Config, layout models.Layout) error {
	if cfg != nil && cfg.Workspace.UsesCore() && len(layout.Panes) > 1 {
		return fmt.Errorf("herdr Core runs one terminal per workspace; multi-pane layouts require tmux")
	}
	return nil
}

func (s *Sessions) Resolve(ctx context.Context, r Request) (Session, error) {
	return s.selected.Resolve(ctx, r)
}

func (s *Sessions) ResolveAll(ctx context.Context, requests []Request) ([]Session, error) {
	return s.selected.ResolveAll(ctx, requests)
}

func (s *Sessions) ResolveAllBestEffort(ctx context.Context, requests []Request) ([]Resolution, error) {
	return s.selected.ResolveAllBestEffort(ctx, requests)
}

func (s *Sessions) LiveEndpoints(ctx context.Context, r Request) ([]Endpoint, error) {
	return s.selected.LiveEndpoints(ctx, r)
}

func (s *Sessions) ResolveLive(ctx context.Context, r Request) (Endpoint, error) {
	return s.selected.ResolveLive(ctx, r)
}

// RepairLive returns the workspace's live endpoint, ready to attach, and never
// creates one. Core terminals need no repair.
func (s *Sessions) RepairLive(ctx context.Context, r Request) (Endpoint, error) {
	if s.core != nil {
		return s.core.ResolveLive(ctx, r)
	}
	return tmuxEndpointResult(s.tmux.sessions.RepairLive(ctx, r.Tmux()))
}

func (s *Sessions) EstablishWithGeneration(ctx context.Context, name, path, generation string, layout models.Layout) (Endpoint, error) {
	return s.selected.Establish(ctx, Request{SessionName: name, WorkspacePath: path, WorkspaceGeneration: generation}, "", layout)
}

func (s *Sessions) EstablishExpectedWithGeneration(ctx context.Context, name, expected, path, generation string, layout models.Layout) (Endpoint, error) {
	return s.selected.Establish(ctx, Request{SessionName: name, WorkspacePath: path, WorkspaceGeneration: generation}, expected, layout)
}

// EstablishDirectory keeps a directory workspace's path identity while
// recording the guarded checkout that contains it.
func (s *Sessions) EstablishDirectory(ctx context.Context, name, expected, path, containingGeneration string, layout models.Layout) (Endpoint, error) {
	return s.selected.Establish(ctx, Request{SessionName: name, WorkspacePath: path, ContainingGeneration: containingGeneration}, expected, layout)
}

// EstablishProtected starts or reuses a pull-request workspace's blank shell
// on Core. Protected tmux workspaces use their own isolated servers instead.
func (s *Sessions) EstablishProtected(ctx context.Context, r Request) (Endpoint, error) {
	if s.core == nil {
		return Endpoint{}, fmt.Errorf("herdr Core backend is not selected")
	}
	r.Protected = true
	return s.core.Establish(ctx, r, "", tmux.BlankLayout())
}

func (s *Sessions) runtime(e Endpoint) (backend, error) {
	if !e.IsCore() {
		return s.tmux, nil
	}
	if s.core == nil || e.CoreSocket != s.core.core.Socket() {
		return nil, fmt.Errorf("workspace runtime route changed; refresh before using this Core workspace")
	}
	return s.core, nil
}

func (s *Sessions) PrepareResidentAttach(ctx context.Context, e Endpoint) (*exec.Cmd, error) {
	b, err := s.runtime(e)
	if err != nil {
		return nil, err
	}
	return b.PrepareResidentAttach(ctx, e)
}

func (s *Sessions) Attach(ctx context.Context, e Endpoint) error {
	b, err := s.runtime(e)
	if err != nil {
		return err
	}
	return b.Attach(ctx, e)
}

func (s *Sessions) KillMatching(ctx context.Context, e Endpoint, r Request) error {
	b, err := s.runtime(e)
	if err != nil {
		return err
	}
	return b.KillMatching(ctx, e, r)
}

// InspectTmuxSession identifies the session KillMatching would end at a tmux
// endpoint.
func (s *Sessions) InspectTmuxSession(ctx context.Context, e Endpoint) (tmux.SessionInstance, error) {
	return s.tmux.sessions.InspectSession(ctx, e.Tmux())
}

// TmuxSessionPanes describes the panes that KillMatching would end.
func (s *Sessions) TmuxSessionPanes(ctx context.Context, e Endpoint) (tmux.SessionPanes, error) {
	return s.tmux.sessions.SessionPanes(ctx, e.Tmux())
}

// tmuxBackend adapts tmux workspace sessions to runtime-neutral endpoints.
type tmuxBackend struct{ sessions *tmux.WorkspaceSessions }

func tmuxSession(session tmux.WorkspaceSession) Session {
	return Session{Endpoint: TmuxEndpoint(session.Endpoint), Live: session.Live}
}

func tmuxRequests(requests []Request) []tmux.WorkspaceEndpointRequest {
	out := make([]tmux.WorkspaceEndpointRequest, len(requests))
	for i, r := range requests {
		out[i] = r.Tmux()
	}
	return out
}

func tmuxEndpointResult(endpoint tmux.SessionEndpoint, err error) (Endpoint, error) {
	if errors.Is(err, tmux.ErrWorkspaceSessionChanged) {
		return Endpoint{}, fmt.Errorf("%w: %w", ErrSessionChanged, err)
	}
	if err != nil {
		return Endpoint{}, err
	}
	return TmuxEndpoint(endpoint), nil
}

func (b tmuxBackend) Resolve(ctx context.Context, r Request) (Session, error) {
	session, err := b.sessions.Resolve(ctx, r.Tmux())
	return tmuxSession(session), err
}

func (b tmuxBackend) ResolveAll(ctx context.Context, requests []Request) ([]Session, error) {
	sessions, err := b.sessions.ResolveAll(ctx, tmuxRequests(requests))
	if err != nil {
		return nil, err
	}
	out := make([]Session, len(sessions))
	for i, session := range sessions {
		out[i] = tmuxSession(session)
	}
	return out, nil
}

func (b tmuxBackend) ResolveAllBestEffort(ctx context.Context, requests []Request) ([]Resolution, error) {
	resolutions, err := b.sessions.ResolveAllBestEffort(ctx, tmuxRequests(requests))
	if err != nil {
		return nil, err
	}
	out := make([]Resolution, len(resolutions))
	for i, resolution := range resolutions {
		out[i] = Resolution{Session: tmuxSession(resolution.Session), Err: resolution.Err}
	}
	return out, nil
}

func (b tmuxBackend) LiveEndpoints(ctx context.Context, r Request) ([]Endpoint, error) {
	endpoints, err := b.sessions.LiveEndpoints(ctx, r.Tmux())
	if err != nil {
		return nil, err
	}
	out := make([]Endpoint, len(endpoints))
	for i, endpoint := range endpoints {
		out[i] = TmuxEndpoint(endpoint)
	}
	return out, nil
}

func (b tmuxBackend) ResolveLive(ctx context.Context, r Request) (Endpoint, error) {
	return tmuxEndpointResult(b.sessions.ResolveLive(ctx, r.Tmux()))
}

func (b tmuxBackend) Establish(ctx context.Context, r Request, expected string, layout models.Layout) (Endpoint, error) {
	if r.Protected {
		return Endpoint{}, fmt.Errorf("protected tmux workspaces are established by kwt pr attach")
	}
	return tmuxEndpointResult(b.sessions.EstablishExpectedWithGeneration(ctx, r.SessionName, expected, r.WorkspacePath, r.WorkspaceGeneration, layout))
}

func (b tmuxBackend) PrepareResidentAttach(ctx context.Context, e Endpoint) (*exec.Cmd, error) {
	return b.sessions.PrepareResidentAttach(ctx, e.Tmux())
}

func (b tmuxBackend) Attach(ctx context.Context, e Endpoint) error {
	return b.sessions.Attach(ctx, e.Tmux())
}

func (b tmuxBackend) KillMatching(ctx context.Context, e Endpoint, r Request) error {
	return b.sessions.KillMatching(ctx, e.Tmux(), r.Tmux())
}

// coreBackend runs each workspace as one Herdr Core terminal.
type coreBackend struct {
	core        *herdrcore.Core
	scratchHome string
}

func coreWorkspace(r Request) herdrcore.Workspace {
	return herdrcore.Workspace{Directory: r.WorkspacePath, Generation: r.WorkspaceGeneration, ContainingGeneration: r.ContainingGeneration, Identifier: r.SessionName, Protected: r.Protected}
}

func endpointWorkspace(e Endpoint) herdrcore.Workspace {
	return herdrcore.Workspace{Directory: e.WorkspacePath, Generation: e.WorkspaceGeneration, Protected: e.Protected}
}

// endpoint reports a live terminal's own session name, or the intended name
// of a workspace with no live terminal.
func (b *coreBackend) endpoint(t *herdrcore.Terminal, r Request) Endpoint {
	e := Endpoint{Runtime: models.WorkspaceBackendHerdrCore, SessionName: r.SessionName, CoreSocket: b.core.Socket(),
		WorkspacePath: r.WorkspacePath, WorkspaceGeneration: r.WorkspaceGeneration, Protected: r.Protected}
	if t != nil {
		e.SessionName, e.Address, e.CreatedMS = t.Identifier(), t.Address, t.CreatedMS
	}
	return e
}

func coreError(err error) error {
	switch {
	case errors.Is(err, herdrcore.ErrIdentityChanged):
		return fmt.Errorf("%w: %w", ErrSessionChanged, err)
	case errors.Is(err, herdrcore.ErrNotLive):
		return fmt.Errorf("%w: %w", ErrNotLive, err)
	}
	return err
}

func (b *coreBackend) Resolve(ctx context.Context, r Request) (Session, error) {
	resolutions, err := b.ResolveAllBestEffort(ctx, []Request{r})
	if err != nil {
		return Session{}, err
	}
	return resolutions[0].Session, resolutions[0].Err
}

func (b *coreBackend) ResolveAll(ctx context.Context, requests []Request) ([]Session, error) {
	resolutions, err := b.ResolveAllBestEffort(ctx, requests)
	if err != nil {
		return nil, err
	}
	out := make([]Session, len(resolutions))
	for i, resolution := range resolutions {
		if resolution.Err != nil {
			return nil, resolution.Err
		}
		out[i] = resolution.Session
	}
	return out, nil
}

// ResolveAllBestEffort reads Core's inventory once for every request. When
// Core cannot be read, each request reports its intended offline endpoint
// with the observation error.
func (b *coreBackend) ResolveAllBestEffort(ctx context.Context, requests []Request) ([]Resolution, error) {
	if len(requests) == 0 {
		return []Resolution{}, nil
	}
	terminals, listErr := b.core.List(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]Resolution, len(requests))
	for i, r := range requests {
		if listErr != nil {
			out[i] = Resolution{Session: Session{Endpoint: b.endpoint(nil, r)}, Err: listErr}
			continue
		}
		terminal, err := b.core.Select(terminals, coreWorkspace(r))
		out[i] = Resolution{Session: Session{Endpoint: b.endpoint(terminal, r), Live: terminal != nil}, Err: coreError(err)}
	}
	return out, nil
}

func (b *coreBackend) LiveEndpoints(ctx context.Context, r Request) ([]Endpoint, error) {
	session, err := b.Resolve(ctx, r)
	if err != nil {
		return nil, err
	}
	if !session.Live {
		return []Endpoint{}, nil
	}
	return []Endpoint{session.Endpoint}, nil
}

func (b *coreBackend) ResolveLive(ctx context.Context, r Request) (Endpoint, error) {
	session, err := b.Resolve(ctx, r)
	if err != nil {
		return Endpoint{}, err
	}
	if !session.Live {
		return Endpoint{}, ErrNotLive
	}
	return session.Endpoint, nil
}

func (b *coreBackend) Establish(ctx context.Context, r Request, expected string, layout models.Layout) (Endpoint, error) {
	if len(layout.Panes) > 1 {
		return Endpoint{}, fmt.Errorf("herdr Core runs one terminal per workspace; multi-pane layouts require tmux")
	}
	w := coreWorkspace(r)
	if len(layout.Panes) == 1 {
		w.Command = layout.Panes[0]
	}
	if b.scratchHome != "" && shared.ValidateWorktreeGeneration(r.WorkspaceGeneration) == nil {
		if dir, err := scratch.EnsureDir(b.scratchHome, r.WorkspaceGeneration); err == nil {
			w.ScratchDir = dir
		}
	}
	terminal, err := b.core.Establish(ctx, w, expected)
	if err != nil {
		return Endpoint{}, coreError(err)
	}
	return b.endpoint(terminal, r), nil
}

func (b *coreBackend) PrepareResidentAttach(ctx context.Context, e Endpoint) (*exec.Cmd, error) {
	cmd, err := b.core.PrepareAttach(ctx, endpointWorkspace(e), e.Address, e.CreatedMS)
	return cmd, coreError(err)
}

func (b *coreBackend) Attach(ctx context.Context, e Endpoint) error {
	cmd, err := b.PrepareResidentAttach(ctx, e)
	if err != nil {
		return err
	}
	return cmd.Run()
}

func (b *coreBackend) KillMatching(ctx context.Context, e Endpoint, r Request) error {
	if e.WorkspacePath != r.WorkspacePath || e.WorkspaceGeneration != r.WorkspaceGeneration {
		return fmt.Errorf("herdr Core workspace registration changed; refresh before stopping it")
	}
	return coreError(b.core.Stop(ctx, endpointWorkspace(e), e.Address, e.CreatedMS))
}
