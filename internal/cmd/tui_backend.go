package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/fleet"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/status"
	"go.kenn.io/kwt/internal/tmux"
	dashboard "go.kenn.io/kwt/internal/tui"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

type tuiBackend struct {
	// sessionPanes needs no mu, which a running creation holds, so that the
	// deletion question can use it at any time.
	sessionPanes atomic.Pointer[sessionPanesFunc]

	// mu serializes inventory refresh with every operation that reads or
	// mutates backend configuration and its derived tmux coordinators.
	mu                        sync.Mutex
	cfg                       *models.Config
	workspaceSessions         *workspaceRuntime.Sessions
	protectedNames            []string
	launchDir                 string
	launchProjectRegistered   bool
	launchWorkspaceRegistered bool
	discoverGlobalWorktrees   func(string) ([]*discovery.GlobalWorktreeEntry, error)
	discoverProjectWorktrees  func(string) ([]*discovery.GlobalWorktreeEntry, error)
	discoverLaunchWorktrees   func(string) ([]*discovery.GlobalWorktreeEntry, error)
	collectStatuses           func(context.Context, string, []*discovery.GlobalWorktreeEntry, []string) (map[string]*models.WorktreeStatus, []string, error)
	resolveSessions           func(context.Context, []workspaceRuntime.Request) ([]workspaceRuntime.Session, error)
	liveEndpoints             func(context.Context, workspaceRuntime.Request) ([]workspaceRuntime.Endpoint, error)
	resolveLive               func(context.Context, workspaceRuntime.Request) (workspaceRuntime.Endpoint, error)
	ensureDirectory           func(context.Context, string, string, string, models.Layout) (workspaceRuntime.Endpoint, error)
	repairLive                func(context.Context, workspaceRuntime.Request) (workspaceRuntime.Endpoint, error)
	ensureWorktree            func(context.Context, string, string, string, models.Layout) (workspaceRuntime.Endpoint, error)
	attachSession             func(context.Context, workspaceRuntime.Endpoint) error
	prepareResidentAttach     func(context.Context, workspaceRuntime.Endpoint) (*exec.Cmd, error)
	cleanupEndpoint           func(context.Context, workspaceRuntime.Endpoint, workspaceRuntime.Request) error
	killProtectedEndpoint     func(context.Context, workspaceRuntime.Endpoint, workspaceRuntime.Request) error
	registerProject           func(context.Context, models.Project) error
	registerWorkspace         func(models.Workspace) (models.Workspace, error)
	unregisterWorkspace       func(name string) error
	readFleetState            func(context.Context, *models.Config) (fleet.FleetState, error)
	loadTargetConfig          func(string, bool) (*models.Config, error)
	now                       func() time.Time
	queryInventory            func(context.Context, kwt.Request, bool, io.Writer) (kwt.Result, error)
	removeWorktree            func(context.Context, kwt.RemovalRequest) (kwt.RemovalResult, error)
	resolveRemovalRoot        func(context.Context, dashboard.Row, *models.Config) (string, error)
	runProjectOperation       func(context.Context, string, bool, []string, func() error) error
	notices                   *dashboardNotices
}

type tuiRemovalEndpoint struct {
	Endpoint  workspaceRuntime.Endpoint
	Protected bool
}

type tuiRemovalOperation struct {
	request               kwt.RemovalRequest
	row                   dashboard.Row
	confirmed             dashboard.SessionDeletion
	endpointRequest       workspaceRuntime.Request
	config                *models.Config
	remove                func(context.Context, kwt.RemovalRequest) (kwt.RemovalResult, error)
	liveEndpoints         func(context.Context, workspaceRuntime.Request) ([]workspaceRuntime.Endpoint, error)
	cleanupEndpoint       func(context.Context, workspaceRuntime.Endpoint, workspaceRuntime.Request) error
	killProtectedEndpoint func(context.Context, workspaceRuntime.Endpoint, workspaceRuntime.Request) error
	sessionPanes          sessionPanesFunc
	killSession           func(dashboard.Row) error
}

type removedWorktreeCleanupError struct{ err error }

type tuiRemovalRefreshRequiredError struct{ err error }

func (e *removedWorktreeCleanupError) Error() string { return e.err.Error() }
func (e *removedWorktreeCleanupError) Unwrap() error { return e.err }
func (*removedWorktreeCleanupError) WorktreeRemoved() bool {
	return true
}

func (e *tuiRemovalRefreshRequiredError) Error() string { return e.err.Error() }
func (e *tuiRemovalRefreshRequiredError) Unwrap() error { return e.err }
func (*tuiRemovalRefreshRequiredError) RefreshRequired() bool {
	return true
}

type createdWithSetupProblemsError struct {
	branch   string
	problems []string
}

func (e *createdWithSetupProblemsError) Error() string {
	// The dashboard shows errors on one line; setup commands can span several.
	return fmt.Sprintf(
		"created %s, but its setup had problems: %s",
		e.branch, strings.Join(strings.Fields(strings.Join(e.problems, "; ")), " "),
	)
}
func (*createdWithSetupProblemsError) RefreshRequired() bool { return true }

func newTUIBackend(cfg *models.Config) *tuiBackend {
	launchDir, _ := os.Getwd()
	return newTUIBackendWithLaunchDir(cfg, launchDir)
}

func newTUIBackendWithLaunchDir(cfg *models.Config, launchDir string) *tuiBackend {
	protectedNames := credentials.ProtectedNames(cfg)
	notices := &dashboardNotices{}
	sessions := newConfiguredWorkspaceSessions(cfg, protectedNames, notices)
	backend := &tuiBackend{
		cfg:               cfg,
		workspaceSessions: sessions,
		protectedNames:    protectedNames,
		launchDir:         launchDir,
		// Registered projects flow into base-dir discovery so a registered
		// canonical identity wins over a fork origin (the same precedence
		// applyProjectIdentityFallback applies to per-project discovery).
		discoverGlobalWorktrees: func(baseDir string) ([]*discovery.GlobalWorktreeEntry, error) {
			return discoverLegacyTUIWorktrees(baseDir, cfg.Projects)
		},
		discoverProjectWorktrees: discoverLaunchRepoWorktrees,
		discoverLaunchWorktrees:  discoverLaunchRepoWorktrees,
		collectStatuses:          collectTUIStatuses,
		resolveSessions: bestEffortDashboardSessionResolver(
			sessions.ResolveAllBestEffort,
			tmuxDiagnosticReporter(notices),
		),
		liveEndpoints:         sessions.LiveEndpoints,
		resolveLive:           sessions.ResolveLive,
		ensureDirectory:       directoryEstablisher(sessions),
		repairLive:            sessions.RepairLive,
		ensureWorktree:        sessions.EstablishWithGeneration,
		attachSession:         sessions.Attach,
		prepareResidentAttach: sessions.PrepareResidentAttach,
		registerProject:       registerProjectWithLifecycle,
		registerWorkspace:     config.RegisterWorkspace,
		unregisterWorkspace:   config.UnregisterWorkspace,
		readFleetState:        readTUIFleetState,
		removeWorktree:        daemonctl.RemoveWorktree,
		resolveRemovalRoot:    repositoryRootForRowWithConfig,
		runProjectOperation:   runTUIProjectOperation,
		now:                   time.Now,
		notices:               notices,
	}
	backend.cleanupEndpoint = sessions.KillMatching
	backend.setSessionPanes(sessions.TmuxSessionPanes)
	backend.killProtectedEndpoint = backend.killProtectedTUIEndpoint
	backend.loadTargetConfig = func(repoRoot string, interactive bool) (*models.Config, error) {
		return config.LoadForTargetFrom(backend.cfg, repoRoot, interactive)
	}
	return backend
}

func (b *tuiBackend) ListFast(ctx context.Context) ([]dashboard.Row, []string, error) {
	return b.list(ctx, false)
}

func (b *tuiBackend) List(ctx context.Context) ([]dashboard.Row, []string, error) {
	return b.list(ctx, true)
}

func (b *tuiBackend) LoadInventory(ctx context.Context, request dashboard.InventoryRequest) (dashboard.InventoryResult, error) {
	b.mu.Lock()
	queryInventory := b.queryInventory
	launchDir := b.launchDir
	b.mu.Unlock()
	if queryInventory == nil {
		rows, warnings, err := b.list(ctx, request.CollectStatuses)
		return dashboard.InventoryResult{Rows: rows, Warnings: warnings, Current: err == nil}, err
	}

	query := kwt.Request{IncludeProtectedSockets: true}
	interactive := config.StdinInteractive()
	switch request.Scope {
	case dashboard.InventoryCachedDashboard:
		query.View = kwt.ViewDashboard
		query.LaunchDirectory = launchDir
	case dashboard.InventoryCurrentRepository:
		info, statErr := os.Stat(request.WorkingDirectory)
		if statErr != nil {
			return dashboard.InventoryResult{}, fmt.Errorf("repository refresh working directory: %w", statErr)
		}
		if !info.IsDir() {
			return dashboard.InventoryResult{}, fmt.Errorf("repository refresh working directory is not a directory")
		}
		query.View = kwt.ViewRepository
		query.WorkingDirectory = request.WorkingDirectory
		interactive = false
	case dashboard.InventoryCurrentDashboard:
		query.View = kwt.ViewDashboard
		query.LaunchDirectory = launchDir
		query.RequireCurrent = true
	default:
		return dashboard.InventoryResult{}, fmt.Errorf("unknown inventory scope %d", request.Scope)
	}

	result, err := queryInventory(ctx, query, interactive, b.notices)
	if err != nil {
		return dashboard.InventoryResult{}, err
	}
	entries := make([]*discovery.GlobalWorktreeEntry, 0, len(result.Snapshot.Entries))
	for _, entry := range result.Snapshot.Entries {
		entries = append(entries, dashboardInventoryEntry(entry, inventoryCoreSocket(result.Snapshot)))
	}
	var repositoryProtectedNames []string
	if request.Scope == dashboard.InventoryCurrentRepository &&
		result.Freshness == kwt.Fresh && result.Snapshot.Config != nil {
		repositoryProtectedNames = credentials.ProtectedNames(result.Snapshot.Config)
	}

	b.mu.Lock()
	if request.Scope == dashboard.InventoryCurrentDashboard && result.Freshness == kwt.Fresh {
		if err := b.applyInventoryConfigLocked(result.Snapshot.Config); err != nil {
			b.mu.Unlock()
			return dashboard.InventoryResult{}, err
		}
		launchEntries := make([]*discovery.GlobalWorktreeEntry, 0, len(result.Snapshot.LaunchEntries))
		for _, entry := range result.Snapshot.LaunchEntries {
			launchEntries = append(launchEntries, dashboardInventoryEntry(entry, inventoryCoreSocket(result.Snapshot)))
		}
		b.registerLaunchProject(ctx, launchEntries)
		b.registerLaunchWorkspace(launchEntries)
	}
	baseDir := ""
	var workspaces []models.Workspace
	if b.cfg != nil {
		baseDir = b.cfg.Worktree.BaseDir
		if request.Scope != dashboard.InventoryCurrentRepository {
			workspaces = append([]models.Workspace(nil), b.cfg.Workspaces...)
		}
	}
	collectStatuses := b.collectStatuses
	protectedNames := append([]string(nil), b.protectedNames...)
	if repositoryProtectedNames != nil {
		protectedNames = repositoryProtectedNames
	}
	resolveSessions := b.resolveSessions
	b.mu.Unlock()

	var statusByPath map[string]*models.WorktreeStatus
	var warnings []string
	if request.CollectStatuses && collectStatuses != nil {
		statusByPath, warnings, err = collectStatuses(ctx, baseDir, entries, protectedNames)
		if err != nil {
			return dashboard.InventoryResult{}, err
		}
	}
	worktreeSessions, directorySessions, err := resolveDashboardSessionsWith(
		ctx, resolveSessions, entries, workspaces,
	)
	if err != nil {
		return dashboard.InventoryResult{}, err
	}
	rows := make([]dashboard.Row, 0, len(entries)+len(workspaces))
	for index, entry := range entries {
		worktreeStatus := statusByPath[entry.Path]
		if worktreeStatus == nil {
			worktreeStatus = unknownStatusForEntry(entry)
		}
		rows = append(rows, buildTUIRow(entry, worktreeStatus, worktreeSessions[index]))
	}
	rows = append(rows, workspaceRows(workspaces, directorySessions)...)
	if request.Scope == dashboard.InventoryCurrentRepository {
		if err := validateRepositoryRows(rows, request.ProjectIdentity, request.WorkingDirectory); err != nil {
			return dashboard.InventoryResult{}, err
		}
	}
	return dashboard.InventoryResult{
		Rows:       rows,
		Warnings:   append(b.notices.take(), warnings...),
		ObservedAt: result.ObservedAt,
		Current:    result.Freshness == kwt.Fresh,
	}, nil
}

func validateRepositoryRows(rows []dashboard.Row, expected, workingDirectory string) error {
	if len(rows) == 0 {
		return fmt.Errorf("repository refresh returned no worktrees")
	}
	mainFound := false
	anchorFound := false
	for _, row := range rows {
		if row.Entry == nil || !lifecycle.EqualProjectIdentity(dashboardProjectIdentity(row), expected) {
			return fmt.Errorf("repository refresh returned unrelated repository")
		}
		mainFound = mainFound || row.Entry.IsMain
		anchorFound = anchorFound || utils.IsSameOrChildPath(workingDirectory, row.Entry.Path)
	}
	if !mainFound {
		return fmt.Errorf("repository refresh returned no main worktree")
	}
	if !anchorFound {
		return fmt.Errorf("repository refresh anchor is outside returned worktrees")
	}
	return nil
}

func dashboardProjectIdentity(row dashboard.Row) string {
	if row.Entry == nil || row.Entry.RepositoryInfo == nil {
		return ""
	}
	info := row.Entry.RepositoryInfo
	if info.FullPath != "" {
		return info.FullPath
	}
	if info.Host != "" && info.Owner != "" && info.Repository != "" {
		return path.Join(info.Host, info.Owner, info.Repository)
	}
	return ""
}

func (b *tuiBackend) list(ctx context.Context, includeStatuses bool) ([]dashboard.Row, []string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.queryInventory != nil {
		return b.listDaemon(ctx, includeStatuses)
	}
	// The nil branch is retained only as an injected unit-test seam for the
	// existing dashboard mutation/status tests. runTUI always installs the
	// daemon query before the model can call ListFast or List.

	var (
		entries           []*discovery.GlobalWorktreeEntry
		registeredEntries []*discovery.GlobalWorktreeEntry
		launchEntries     []*discovery.GlobalWorktreeEntry
		discoveryErr      error
		registeredErr     error
		launchErr         error
		startup           sync.WaitGroup
	)
	startup.Add(3)
	go func() {
		defer startup.Done()
		entries, discoveryErr = b.discoverGlobalWorktrees(
			b.cfg.Worktree.BaseDir,
		)
	}()
	go func() {
		defer startup.Done()
		registeredEntries, registeredErr =
			b.loadRegisteredProjectInventory()
	}()
	go func() {
		defer startup.Done()
		launchEntries, launchErr = b.discoverLaunchWorktrees(b.launchDir)
	}()
	startup.Wait()

	if discoveryErr != nil {
		return nil, nil, fmt.Errorf("failed to discover worktrees: %w", discoveryErr)
	}
	if registeredErr != nil {
		return nil, nil, fmt.Errorf(
			"failed to discover registered project worktrees: %w",
			registeredErr,
		)
	}
	if launchErr != nil {
		return nil, nil, fmt.Errorf("failed to discover launch repository worktrees: %w", launchErr)
	}
	entries = mergeTUIEntries(entries, registeredEntries)
	b.registerLaunchProject(ctx, launchEntries)
	b.registerLaunchWorkspace(launchEntries)
	entries = mergeTUIEntries(entries, launchEntries)
	worktreeSessions, directorySessions, err := b.resolveDashboardSessions(
		ctx,
		entries,
		b.cfg.Workspaces,
	)
	if err != nil {
		return nil, nil, err
	}

	var statusByPath map[string]*models.WorktreeStatus
	var statusWarnings []string
	if includeStatuses {
		statusByPath, statusWarnings, discoveryErr = b.collectStatuses(
			ctx,
			b.cfg.Worktree.BaseDir,
			entries,
			b.protectedNames,
		)
		if discoveryErr != nil {
			return nil, nil, discoveryErr
		}
	}

	rows := make([]dashboard.Row, 0, len(entries))
	for index, entry := range entries {
		st := statusByPath[entry.Path]
		if st == nil {
			st = unknownStatusForEntry(entry)
		}
		rows = append(rows, buildTUIRow(entry, st, worktreeSessions[index]))
	}
	rows = append(rows, workspaceRows(b.cfg.Workspaces, directorySessions)...)
	return rows, statusWarnings, nil
}

func (b *tuiBackend) listDaemon(ctx context.Context, includeStatuses bool) ([]dashboard.Row, []string, error) {
	result, err := b.queryInventory(
		ctx,
		kwt.Request{
			View: kwt.ViewDashboard, LaunchDirectory: b.launchDir,
			RequireCurrent:          includeStatuses,
			IncludeProtectedSockets: true,
		},
		config.StdinInteractive(),
		b.notices,
	)
	if err != nil {
		return nil, nil, err
	}
	entries := make([]*discovery.GlobalWorktreeEntry, 0, len(result.Snapshot.Entries))
	for _, entry := range result.Snapshot.Entries {
		entries = append(entries, dashboardInventoryEntry(entry, inventoryCoreSocket(result.Snapshot)))
	}
	renderWorkspaces := result.Snapshot.Workspaces
	if includeStatuses && result.Freshness == kwt.Fresh {
		if err := b.applyInventoryConfigLocked(result.Snapshot.Config); err != nil {
			return nil, nil, err
		}
		launchEntries := make([]*discovery.GlobalWorktreeEntry, 0, len(result.Snapshot.LaunchEntries))
		for _, entry := range result.Snapshot.LaunchEntries {
			launchEntries = append(launchEntries, dashboardInventoryEntry(entry, inventoryCoreSocket(result.Snapshot)))
		}
		b.registerLaunchProject(ctx, launchEntries)
		b.registerLaunchWorkspace(launchEntries)
		renderWorkspaces = append([]models.Workspace(nil), b.cfg.Workspaces...)
	}
	var statusByPath map[string]*models.WorktreeStatus
	var statusWarnings []string
	if includeStatuses {
		statusByPath, statusWarnings, err = b.collectStatuses(
			ctx,
			b.cfg.Worktree.BaseDir,
			entries,
			b.protectedNames,
		)
		if err != nil {
			return nil, nil, err
		}
	}
	worktreeSessions, directorySessions, err := b.resolveDashboardSessions(
		ctx,
		entries,
		renderWorkspaces,
	)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]dashboard.Row, 0, len(entries))
	for index, entry := range entries {
		status := statusByPath[entry.Path]
		if status == nil {
			status = unknownStatusForEntry(entry)
		}
		rows = append(rows, buildTUIRow(entry, status, worktreeSessions[index]))
	}
	rows = append(rows, workspaceRows(renderWorkspaces, directorySessions)...)
	return rows, statusWarnings, nil
}

func (b *tuiBackend) applyInventoryConfig(effective *models.Config) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applyInventoryConfigLocked(effective)
}

func (b *tuiBackend) applyInventoryConfigLocked(effective *models.Config) error {
	if effective == nil {
		return service.NewError(
			service.TransportFailure,
			"kwt daemon returned fresh inventory without effective configuration",
			true,
			nil,
			nil,
		)
	}
	if b.cfg == nil {
		b.cfg = effective
	} else {
		*b.cfg = *effective
	}
	b.protectedNames = credentials.ProtectedNames(b.cfg)
	b.workspaceSessions = workspaceRuntime.New(b.cfg, tmux.WorkspaceSessionsOptions{
		StripNames:       b.protectedNames,
		ReportDiagnostic: b.reportTmuxDiagnostic,
	})
	b.resolveSessions = bestEffortDashboardSessionResolver(
		b.workspaceSessions.ResolveAllBestEffort,
		b.reportTmuxDiagnostic,
	)
	b.liveEndpoints = b.workspaceSessions.LiveEndpoints
	b.resolveLive = b.workspaceSessions.ResolveLive
	b.ensureDirectory = directoryEstablisher(b.workspaceSessions)
	b.repairLive = b.workspaceSessions.RepairLive
	b.ensureWorktree = b.workspaceSessions.EstablishWithGeneration
	b.attachSession = b.workspaceSessions.Attach
	b.prepareResidentAttach = b.workspaceSessions.PrepareResidentAttach
	b.cleanupEndpoint = b.workspaceSessions.KillMatching
	b.setSessionPanes(b.workspaceSessions.TmuxSessionPanes)
	return nil
}

func (b *tuiBackend) reportTmuxDiagnostic(err error) {
	tmuxDiagnosticReporter(b.notices)(err)
}

// inventoryCoreSocket is the Core route the inventory observed, so dashboard
// rows built from it reach the same Core and a later route change is caught.
func inventoryCoreSocket(snapshot kwt.Snapshot) string {
	if snapshot.Config == nil || !snapshot.Config.Workspace.UsesCore() {
		return ""
	}
	return snapshot.Config.Workspace.CoreSocket
}

func dashboardInventoryEntry(entry kwt.Entry, coreSocket string) *discovery.GlobalWorktreeEntry {
	if entry.WorkspaceRuntime != models.WorkspaceBackendHerdrCore {
		coreSocket = ""
	}
	var info *url.RepositoryInfo
	if entry.Repository.FullPath != "" {
		info = &url.RepositoryInfo{
			Host: entry.Repository.Host, Owner: entry.Repository.Owner,
			Repository: entry.Repository.Name, FullPath: entry.Repository.FullPath,
		}
	}
	return &discovery.GlobalWorktreeEntry{
		RepositoryURL: entry.Repository.URL, RepositoryInfo: info,
		Path: entry.Path, Branch: entry.Branch, CommitHash: entry.CommitHash,
		IsMain: entry.IsMain, CreatedAt: entry.CreatedAt, Generation: entry.Generation,
		Unreadable: entry.Unreadable, UnreadableReason: entry.UnreadableReason,
		Endpoint: workspaceRuntime.Endpoint{
			Runtime: entry.WorkspaceRuntime, CoreSocket: coreSocket,
			Address: entry.WorkspaceAddress, CreatedMS: entry.WorkspaceCreatedMS,
			WorkspacePath: entry.Path, WorkspaceGeneration: entry.Generation,
			Protected:   entry.TmuxAttachMode == models.TmuxAttachProtected,
			SessionName: entry.SessionName,
			SocketName:  entry.TmuxSocketName,
		},
		TmuxSessionLive: entry.SessionLive,
		TmuxResolved:    true,
		Protected:       entry.TmuxAttachMode == models.TmuxAttachProtected,
	}
}

func (b *tuiBackend) resolveDashboardSessions(
	ctx context.Context,
	entries []*discovery.GlobalWorktreeEntry,
	workspaces []models.Workspace,
) ([]workspaceRuntime.Session, []workspaceRuntime.Session, error) {
	return resolveDashboardSessionsWith(ctx, b.resolveSessions, entries, workspaces)
}

func resolveDashboardSessionsWith(
	ctx context.Context,
	resolveSessions func(context.Context, []workspaceRuntime.Request) ([]workspaceRuntime.Session, error),
	entries []*discovery.GlobalWorktreeEntry,
	workspaces []models.Workspace,
) ([]workspaceRuntime.Session, []workspaceRuntime.Session, error) {
	requests := make([]workspaceRuntime.Request, 0, len(entries)+len(workspaces))
	entryIndexes := make([]int, 0, len(entries))
	worktreeSessions := make([]workspaceRuntime.Session, len(entries))
	for index, entry := range entries {
		if entry.TmuxResolved {
			worktreeSessions[index] = workspaceRuntime.Session{
				Endpoint: entry.Endpoint,
				Live:     entry.TmuxSessionLive,
			}
			continue
		}
		if entry.Protected {
			worktreeSessions[index] = workspaceRuntime.Session{
				Endpoint: entry.Endpoint,
			}
			continue
		}
		sessionName := entry.Endpoint.SessionName
		if entry.RepositoryInfo != nil {
			sessionName = tmux.WorkspaceSessionName(
				entry.RepositoryInfo,
				entry.Branch,
				entry.Path,
			)
		}
		entryIndexes = append(entryIndexes, index)
		requests = append(requests, workspaceRuntime.Request{
			SessionName:         sessionName,
			WorkspacePath:       entry.Path,
			WorkspaceGeneration: entry.Generation,
		})
	}
	directoryOffset := len(requests)
	for _, workspace := range workspaces {
		requests = append(requests, workspaceRuntime.Request{
			SessionName:   tmux.DirWorkspaceSessionName(workspace.Name, workspace.Path),
			WorkspacePath: workspace.Path,
		})
	}
	resolved, err := resolveSessions(ctx, requests)
	if err != nil {
		return nil, nil, err
	}
	if len(resolved) != len(requests) {
		return nil, nil, fmt.Errorf(
			"KWT tmux endpoint resolver returned %d results for %d workspaces",
			len(resolved),
			len(requests),
		)
	}
	for offset, index := range entryIndexes {
		worktreeSessions[index] = resolved[offset]
	}
	directorySessions := append(
		[]workspaceRuntime.Session(nil),
		resolved[directoryOffset:]...,
	)
	return worktreeSessions, directorySessions, nil
}

func bestEffortDashboardSessionResolver(
	resolve func(
		context.Context,
		[]workspaceRuntime.Request,
	) ([]workspaceRuntime.Resolution, error),
	reportDiagnostic func(error),
) func(context.Context, []workspaceRuntime.Request) ([]workspaceRuntime.Session, error) {
	return func(
		ctx context.Context,
		requests []workspaceRuntime.Request,
	) ([]workspaceRuntime.Session, error) {
		resolutions, err := resolve(ctx, requests)
		if err != nil {
			return nil, err
		}
		sessions := make([]workspaceRuntime.Session, len(resolutions))
		for index, resolution := range resolutions {
			sessions[index] = resolution.Session
			if resolution.Err != nil && reportDiagnostic != nil {
				reportDiagnostic(resolution.Err)
			}
		}
		return sessions, nil
	}
}

// MergeFleet overlays hub state onto locally discovered rows. It reads the hub
// synchronously, so callers must keep it off the first-paint path and cancel
// ctx when the result is no longer wanted. Publication remains on explicit
// mutations and sync commands because building a complete host manifest would
// reintroduce fleet-wide status collection here.
func (b *tuiBackend) MergeFleet(ctx context.Context, rows []dashboard.Row) ([]dashboard.Row, []string) {
	b.mu.Lock()
	snapshot := tuiBackend{
		readFleetState: b.readFleetState,
		now:            b.now,
	}
	if b.cfg != nil {
		cfg := *b.cfg
		cfg.Projects = append([]models.Project(nil), b.cfg.Projects...)
		cfg.Workspaces = append([]models.Workspace(nil), b.cfg.Workspaces...)
		snapshot.cfg = &cfg
	}
	b.mu.Unlock()
	return snapshot.mergeFleetRows(ctx, rows)
}

func (b *tuiBackend) mergeFleetRows(ctx context.Context, rows []dashboard.Row) ([]dashboard.Row, []string) {
	if b.cfg == nil || !b.cfg.Fleet.Enabled || b.readFleetState == nil {
		return rows, nil
	}
	state, err := b.readFleetState(ctx, b.cfg)
	currentHost := ""
	if err == nil {
		currentHost, err = hub.CurrentHostID(b.cfg)
	}
	for i := range rows {
		rows[i].HubUnavailable = err != nil
	}
	if err != nil {
		return rows, []string{fmt.Sprintf("sync hub unavailable: %v", err)}
	}
	warnings := make([]string, 0, len(state.Warnings))
	for _, warning := range state.Warnings {
		warnings = append(warnings, warning.String())
	}

	byKey := make(map[string]int, len(rows))
	for i := range rows {
		if key := dashboard.FleetKeyForRow(rows[i]); key != "" {
			byKey[key] = i
		}
	}

	now := b.now()
	for _, fleetRow := range state.Rows {
		// Local presence is decided by the rows just discovered on disk, not
		// by hub observations for this host, which can be stale when a
		// publish fails.
		rowIndex, local := byKey[dashboard.FleetKey(fleetRow.ProjectIdentity, fleetRow.Kind, fleetRowRef(fleetRow))]
		var localRow dashboard.Row
		if local {
			localRow = rows[rowIndex]
		}
		fleetRow = localAwareFleetRow(fleetRow, currentHost, local, localRow, now)
		info := dashboardFleetInfo(fleetRow, fleet.BuildStatusRow(fleetRow, currentHost, now), currentHost, local)
		if info == nil {
			continue
		}
		if local {
			rows[rowIndex].Fleet = info
			continue
		}
		if info.CanMaterialize {
			// MaterializeWorktree needs a registered local project to add
			// the worktree from; do not advertise sync without one.
			if _, ok := b.projectForFleetInfo(info); !ok {
				info.CanMaterialize = false
			}
		}
		if len(info.Hosts) == 0 {
			// Only this host's own stale observation backs the row and the
			// worktree is gone locally; nothing real to show.
			continue
		}
		rows = append(rows, dashboard.Row{Fleet: info})
	}
	return rows, warnings
}

func fleetRowRef(row fleet.FleetRow) string {
	ref := strings.TrimSpace(row.Ref)
	if ref == "" {
		ref = strings.TrimSpace(row.Branch)
	}
	return ref
}

// localAwareFleetRow rebuilds a hub row's observations around local
// discovery: this host's hub observation is dropped (it may be stale when a
// publish failed) and, when the row exists locally, replaced with what is on
// disk right now, so Sync/Dirty/Freshness reflect reality.
func localAwareFleetRow(
	row fleet.FleetRow,
	currentHost string,
	local bool,
	localRow dashboard.Row,
	now time.Time,
) fleet.FleetRow {
	observations := make([]fleet.Observation, 0, len(row.Observations)+1)
	for _, observation := range row.Observations {
		if strings.TrimSpace(observation.HostID) == currentHost {
			continue
		}
		observations = append(observations, observation)
	}
	if local {
		if observation, ok := localFleetObservation(currentHost, localRow, now); ok {
			observations = append(observations, observation)
		}
	}
	row.Observations = observations
	return row
}

func localFleetObservation(currentHost string, localRow dashboard.Row, now time.Time) (fleet.Observation, bool) {
	if localRow.Entry == nil {
		return fleet.Observation{}, false
	}
	head := strings.TrimSpace(localRow.Entry.CommitHash)
	if head == "" {
		return fleet.Observation{}, false
	}
	observation := fleet.Observation{
		HostID:     currentHost,
		Path:       localRow.Entry.Path,
		Head:       head,
		ObservedAt: now,
	}
	if localRow.Status != nil {
		observation.LastActivity = localRow.Status.LastActivity
	}
	// Status is deliberately left zero: local dirt renders from the on-disk
	// worktree status, keeping host-labeled fleet dirt scoped to other hosts.
	return observation, true
}

func (b *tuiBackend) loadRegisteredProjectInventory() (
	[]*discovery.GlobalWorktreeEntry,
	error,
) {
	// Each project discovery spawns git subprocesses; run them concurrently
	// and merge in config order so results stay deterministic.
	results := make([][]*discovery.GlobalWorktreeEntry, len(b.cfg.Projects))
	projectErrors := make([]error, len(b.cfg.Projects))
	var wg sync.WaitGroup
	for i, project := range b.cfg.Projects {
		if project.Path == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			projectEntries, err := b.discoverProjectWorktrees(project.Path)
			if err != nil {
				if shared.IsIncompleteInventory(err) {
					projectErrors[i] = err
				}
				return
			}
			results[i] = applyProjectIdentityFallback(projectEntries, project)
		}()
	}
	wg.Wait()

	var entries []*discovery.GlobalWorktreeEntry
	for _, projectEntries := range results {
		entries = mergeTUIEntries(entries, projectEntries)
	}
	return entries, errors.Join(projectErrors...)
}

// registerLaunchProject persists the launch repository at most once per TUI
// run. Both stages discover it, but rewriting config during each load would
// put bookkeeping back on the startup and refresh paths.
func (b *tuiBackend) registerLaunchProject(
	ctx context.Context,
	entries []*discovery.GlobalWorktreeEntry,
) {
	if b.launchProjectRegistered || b.registerProject == nil {
		return
	}
	project, ok := projectFromEntries(entries, b.launchDir)
	if !ok {
		return
	}
	b.launchProjectRegistered = true
	if existing, found := b.projectByPath(project.Path); found {
		if reusable, ok := reusableExistingProject(existing, project); ok {
			project = reusable
		}
	}
	if err := b.registerProject(ctx, project); err != nil {
		return
	}
	b.upsertProject(project)
}

func workspaceRows(workspaces []models.Workspace, sessions []workspaceRuntime.Session) []dashboard.Row {
	rows := make([]dashboard.Row, 0, len(workspaces))
	for index, workspace := range workspaces {
		if index >= len(sessions) {
			break
		}
		session := sessions[index]
		rows = append(rows, dashboard.Row{
			Workspace: &dashboard.WorkspaceInfo{
				Name: workspace.Name,
				Path: workspace.Path,
			},
			SessionName: session.Endpoint.SessionName,
			SessionLive: session.Live,
			Endpoint:    session.Endpoint,
		})
	}
	return rows
}

// registerLaunchWorkspace records a non-git launch directory as a workspace,
// best-effort, mirroring launch-repo project registration. The home directory
// is never auto-registered: running kwt from ~ is common and would create a
// junk entry. Registration succeeds at most once per backend lifetime, so a
// later refresh never re-registers a workspace the user just unregistered in
// the TUI, and the global config is not rewritten on every List call. A failure
// is tried and reported again, so its warning lasts as long as the problem.
func (b *tuiBackend) registerLaunchWorkspace(launchEntries []*discovery.GlobalWorktreeEntry) {
	if b.launchWorkspaceRegistered {
		return
	}
	b.launchWorkspaceRegistered = true

	if b.registerWorkspace == nil || b.launchDir == "" || len(launchEntries) > 0 {
		return
	}
	if home, err := os.UserHomeDir(); err == nil && samePath(home, b.launchDir) {
		return
	}
	if launchDirAlreadyRegistered(b.cfg, b.launchDir) {
		// Preserve a custom name set via `kwt workspace add --name`: the
		// same-path branch of config.RegisterWorkspace would otherwise
		// overwrite it with the directory's defaulted base name.
		return
	}
	stored, err := b.registerWorkspace(models.Workspace{Path: b.launchDir})
	if err != nil {
		b.launchWorkspaceRegistered = false
		_, _ = fmt.Fprintf(b.notices, "could not add this folder with kwt workspace add: %v\n", err)
		return
	}
	b.cfg.Workspaces = upsertWorkspace(b.cfg.Workspaces, stored)
}

func launchDirAlreadyRegistered(cfg *models.Config, launchDir string) bool {
	if cfg == nil {
		return false
	}
	for _, workspace := range cfg.Workspaces {
		if samePath(workspace.Path, launchDir) {
			return true
		}
	}
	return false
}

func upsertWorkspace(workspaces []models.Workspace, workspace models.Workspace) []models.Workspace {
	for i := range workspaces {
		if samePath(workspaces[i].Path, workspace.Path) {
			workspaces[i] = workspace
			return workspaces
		}
	}
	return append(workspaces, workspace)
}

func (b *tuiBackend) projectByPath(projectPath string) (models.Project, bool) {
	if b.cfg == nil || projectPath == "" {
		return models.Project{}, false
	}
	for _, project := range b.cfg.Projects {
		if project.Path != "" && samePath(project.Path, projectPath) {
			return project, true
		}
	}
	return models.Project{}, false
}

func projectFromEntries(entries []*discovery.GlobalWorktreeEntry, fallbackPath string) (models.Project, bool) {
	var info *url.RepositoryInfo
	remoteURL := ""
	projectPath := fallbackPath
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if info == nil && entry.RepositoryInfo != nil {
			info = entry.RepositoryInfo
			remoteURL = entry.RepositoryURL
		}
		if entry.IsMain && entry.Path != "" {
			projectPath = entry.Path
		}
	}
	if info == nil || projectPath == "" {
		return models.Project{}, false
	}
	info, ok := registrableProjectIdentity(info, remoteURL, projectPath)
	if !ok {
		return models.Project{}, false
	}
	repository := info.FullPath
	if repository == "" {
		repository = path.Join(info.Host, info.Owner, info.Repository)
	}
	return models.Project{
		Repository: repository,
		Name:       info.Repository,
		Path:       projectPath,
	}, true
}

// registrableProjectIdentity gates a git-derived identity behind the
// remote-provenance canonical bar before it is persisted as
// project.Repository. Stored registry identities ride the relaxed CONFIGURED
// bar (url.CanonicalRepositoryIdentity) on every later manifest build, so
// persisting raw origin-derived output would launder a relative dotless
// remote ("cache/team/repo.git" — a machine-local filesystem path git happily
// serves) into a publishable "cache/team/repo" fleet identity. When the
// remote bar rejects the origin, the canonical local-path fallback is
// persisted instead; entries without a remote URL already carry it.
func registrableProjectIdentity(
	info *url.RepositoryInfo, remoteURL, projectPath string,
) (*url.RepositoryInfo, bool) {
	if strings.TrimSpace(remoteURL) == "" {
		return info, true
	}
	if _, ok := url.CanonicalRepositoryIdentityFromRemote(remoteURL); ok {
		return info, true
	}
	localInfo, err := worktree.RepositoryInfoFromLocalPath(projectPath)
	if err != nil {
		return nil, false
	}
	return localInfo, true
}

func (b *tuiBackend) upsertProject(project models.Project) {
	if b.cfg == nil {
		return
	}
	for i := range b.cfg.Projects {
		// A project row represents one local checkout. Matching paths share a
		// registry slot so path-fallback identities can be upgraded to remotes.
		if existing := b.cfg.Projects[i].Path; existing != "" && samePath(existing, project.Path) {
			b.cfg.Projects[i] = project
			return
		}
	}
	b.cfg.Projects = append(b.cfg.Projects, project)
}

func reusableExistingProject(existing, discovered models.Project) (models.Project, bool) {
	// A publish-canonical identity is authoritative: manifest publishing
	// prefers project.Repository over origin, so launch registration must
	// not replace it with an origin-derived identity (e.g. a fork remote).
	// Weaker identities (path-like, local/...) never reach the hub, so an
	// origin-derived identity may upgrade them — but a path fallback must
	// not downgrade a stable one.
	if info, ok := url.CanonicalRepositoryInfo(existing.Repository); ok {
		existing.Repository = info.FullPath
		return existing, true
	}
	return existing, hasStableProjectIdentity(existing) && !hasStableProjectIdentity(discovered)
}

func hasStableProjectIdentity(project models.Project) bool {
	repository := strings.TrimSpace(project.Repository)
	return repository != "" && !url.IsPathFallbackIdentity(repository)
}

func discoverLaunchRepoWorktrees(launchDir string) ([]*discovery.GlobalWorktreeEntry, error) {
	if launchDir == "" {
		return nil, nil
	}

	g := git.New(launchDir)
	repo, err := g.WorktreeRepository(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	listed, err := repo.List(context.Background(), shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	worktrees := models.WorktreeModels(listed)
	if err != nil {
		if shared.IsIncompleteInventory(err) {
			return nil, err
		}
		return nil, nil
	}

	rootPath := launchDir
	if repoRoot, err := g.GetMainRepositoryPath(); err == nil {
		rootPath = repoRoot
	}
	repoURL := ""
	repoInfo := repositoryInfoFromRootPath(rootPath)
	if gotURL, err := g.GetRepositoryURL(); err == nil {
		repoURL = gotURL
		// The remote-derived bar keeps a relative dotless filesystem remote
		// from surfacing as an identity; barred remotes keep the local/...
		// fallback.
		if parsedInfo, ok := url.CanonicalRepositoryInfoFromRemote(gotURL); ok {
			repoInfo = parsedInfo
		}
	}

	entries := make([]*discovery.GlobalWorktreeEntry, 0, len(worktrees))
	for _, wt := range worktrees {
		entries = append(entries, &discovery.GlobalWorktreeEntry{
			RepositoryURL:    repoURL,
			RepositoryInfo:   repoInfo,
			Branch:           wt.Branch,
			Path:             wt.Path,
			CommitHash:       wt.CommitHash,
			IsMain:           wt.IsMain,
			CreatedAt:        wt.CreatedAt,
			Generation:       wt.Generation,
			Unreadable:       wt.Unreadable,
			UnreadableReason: wt.UnreadableReason,
		})
	}
	return entries, nil
}

func applyProjectIdentityFallback(
	entries []*discovery.GlobalWorktreeEntry,
	project models.Project,
) []*discovery.GlobalWorktreeEntry {
	info := repositoryInfoFromProject(project)
	if info == nil {
		return entries
	}
	// Manifest publishing prefers the configured project.Repository over the
	// origin URL only when it is publish-canonical. Mirror that precedence
	// here so local rows and hub rows agree on identity: a canonical
	// configured identity overrides a fork origin, while path-like or
	// local/... identities never reach the hub and must not displace the
	// origin-derived identity that does.
	configuredInfo, override := url.CanonicalRepositoryInfo(project.Repository)
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if override {
			entry.RepositoryInfo = configuredInfo
		} else if entry.RepositoryURL == "" {
			entry.RepositoryInfo = info
		}
	}
	return entries
}

func repositoryInfoFromProject(project models.Project) *url.RepositoryInfo {
	repository := strings.TrimSpace(project.Repository)
	// Path fallbacks are not URLs: parsing a canonical "local/..." identity
	// or retaining a legacy absolute identity produces a different
	// WorkspaceSessionName than the canonical local-path resolver. Reconstruct
	// every path fallback through the same resolver instead.
	if repository != "" && url.IsPathFallbackIdentity(repository) && project.Path != "" {
		if info, err := worktree.RepositoryInfoFromLocalPath(project.Path); err == nil {
			return info
		}
	}
	if repository != "" && !url.IsPathFallbackIdentity(repository) {
		if info, ok := url.CanonicalRepositoryInfo(repository); ok {
			return info
		}
	}

	name := strings.TrimSpace(project.Name)
	if name == "" && project.Path != "" {
		name = filepath.Base(project.Path)
	}
	fullPath := repository
	if fullPath == "" {
		fullPath = project.Path
	}
	if name == "" || fullPath == "" {
		return nil
	}
	return &url.RepositoryInfo{
		Repository: name,
		FullPath:   filepath.ToSlash(fullPath),
	}
}

// repositoryInfoFromRootPath builds the local fallback identity for a
// registered project's root path. It delegates to the single canonical
// resolver so a no-remote project gets the same "local/..." identity that kwt
// list and kwt list -g discovery report, keeping the JSON surfaces joinable.
func repositoryInfoFromRootPath(rootPath string) *url.RepositoryInfo {
	info, err := worktree.RepositoryInfoFromLocalPath(rootPath)
	if err != nil {
		return nil
	}
	return info
}

func mergeTUIEntries(
	globalEntries []*discovery.GlobalWorktreeEntry,
	launchEntries []*discovery.GlobalWorktreeEntry,
) []*discovery.GlobalWorktreeEntry {
	entries := append([]*discovery.GlobalWorktreeEntry(nil), globalEntries...)
	seen := make(map[string]int, len(entries))
	for i, entry := range entries {
		if entry != nil && entry.Path != "" {
			seen[entryPathKey(entry.Path)] = i
		}
	}
	for _, entry := range launchEntries {
		if entry == nil || entry.Path == "" {
			continue
		}
		key := entryPathKey(entry.Path)
		if existing, ok := seen[key]; ok {
			if shouldReplaceTUIEntry(entries[existing], entry) {
				entries[existing] = entry
			}
			continue
		}
		entries = append(entries, entry)
		seen[key] = len(entries) - 1
	}
	return entries
}

func entryPathKey(entryPath string) string {
	return cleanComparablePath(entryPath)
}

func shouldReplaceTUIEntry(
	existing *discovery.GlobalWorktreeEntry,
	incoming *discovery.GlobalWorktreeEntry,
) bool {
	if existing == nil {
		return incoming != nil
	}
	if incoming == nil {
		return false
	}
	if incoming.RepositoryURL != "" && existing.RepositoryURL == "" {
		return true
	}
	return usesPathFallbackIdentity(existing) && hasStableNonPathIdentity(incoming)
}

func usesPathFallbackIdentity(entry *discovery.GlobalWorktreeEntry) bool {
	if entry == nil || entry.RepositoryURL != "" || entry.RepositoryInfo == nil {
		return false
	}
	return url.IsPathFallbackIdentity(entry.RepositoryInfo.FullPath)
}

func hasStableNonPathIdentity(entry *discovery.GlobalWorktreeEntry) bool {
	if entry == nil || entry.RepositoryInfo == nil {
		return false
	}
	info := entry.RepositoryInfo
	if info.FullPath != "" && !url.IsPathFallbackIdentity(info.FullPath) {
		return true
	}
	return info.Host != "" && info.Repository != ""
}

func collectTUIStatuses(
	ctx context.Context,
	baseDir string,
	entries []*discovery.GlobalWorktreeEntry,
	protectedNames []string,
) (map[string]*models.WorktreeStatus, []string, error) {
	worktrees := make([]*models.Worktree, 0, len(entries))
	for _, entry := range entries {
		repository := ""
		if entry.RepositoryInfo != nil {
			repository = entry.RepositoryInfo.FullPath
		}
		worktrees = append(worktrees, &models.Worktree{
			Path:             entry.Path,
			Branch:           entry.Branch,
			Repository:       repository,
			CommitHash:       entry.CommitHash,
			IsMain:           entry.IsMain,
			Unreadable:       entry.Unreadable,
			UnreadableReason: entry.UnreadableReason,
		})
	}

	collector := status.NewStatusCollectorWithOptions(tuiStatusCollectorOptions(baseDir, protectedNames))
	collection, err := collector.CollectAll(ctx, worktrees)
	if err != nil {
		return nil, nil, err
	}
	statusByPath := make(map[string]*models.WorktreeStatus, len(collection.Statuses))
	for _, st := range collection.Statuses {
		statusByPath[st.Path] = st
	}
	warnings := make([]string, 0, min(len(collection.Diagnostics), 8))
	for _, diagnostic := range collection.Diagnostics[:min(len(collection.Diagnostics), 8)] {
		warnings = append(warnings, fmt.Sprintf("status unavailable for %s: %v", diagnostic.Path, diagnostic.Err))
	}
	if len(collection.Diagnostics) > len(warnings) {
		warnings = append(warnings, fmt.Sprintf("status unavailable for %d more worktrees", len(collection.Diagnostics)-len(warnings)))
	}
	return statusByPath, warnings, nil
}

func tuiStatusCollectorOptions(baseDir string, protectedNames []string) status.StatusCollectorOptions {
	return status.StatusCollectorOptions{
		FetchRemote:    true,
		BaseDir:        baseDir,
		ProtectedNames: append([]string(nil), protectedNames...),
	}
}

func buildTUIRow(
	entry *discovery.GlobalWorktreeEntry,
	st *models.WorktreeStatus,
	session workspaceRuntime.Session,
) dashboard.Row {
	return dashboard.Row{
		Entry:       entry,
		Status:      st,
		SessionName: session.Endpoint.SessionName,
		SessionLive: session.Live,
		Endpoint:    session.Endpoint,
	}
}

func readTUIFleetState(ctx context.Context, cfg *models.Config) (fleet.FleetState, error) {
	// Create the client first: when the hub is unusable (bad URL, missing
	// token) this returns immediately instead of paying for a manifest build
	// whose publish would fail anyway.
	client, err := hub.NewClient(cfg)
	if err != nil {
		return fleet.FleetState{}, err
	}
	state, _, notModified, err := client.State(ctx, "")
	if err != nil {
		return fleet.FleetState{}, err
	}
	if notModified {
		return fleet.FleetState{}, nil
	}
	return state, nil
}

func dashboardFleetInfo(row fleet.FleetRow, rendered fleet.StatusRow, currentHost string, local bool) *dashboard.FleetInfo {
	ref := fleetRowRef(row)
	if row.ProjectIdentity == "" || row.Kind == "" || ref == "" {
		return nil
	}
	info := &dashboard.FleetInfo{
		ProjectIdentity: row.ProjectIdentity,
		ProjectName:     rendered.Project,
		Kind:            row.Kind,
		Ref:             ref,
		Branch:          strings.TrimSpace(row.Branch),
		Local:           local,
		Hosts:           fleetDisplayHosts(row.Observations, currentHost, local),
		Sync:            rendered.Sync,
		Dirty:           rendered.Dirty,
		Freshness:       rendered.Freshness,
		AllPrimary:      allRemoteFleetObservationsPrimary(row.Observations, currentHost),
	}
	if info.ProjectName == "" {
		info.ProjectName = strings.TrimSpace(row.ProjectName)
	}
	if info.ProjectName == "" {
		info.ProjectName = row.ProjectIdentity
	}
	if info.Branch == "" && row.Kind == "branch" {
		info.Branch = ref
	}
	info.MaterializeLabel = info.Branch
	if info.MaterializeLabel == "" {
		info.MaterializeLabel = info.Ref
	}
	if !info.Local {
		if observation, ok := fleetMaterializeObservation(row.Observations, currentHost); ok {
			info.MaterializeHost = observation.HostID
			info.RemotePath = observation.Path
			info.RemoteHead = observation.Head
			info.RemoteUpstream = observation.Upstream
			info.RemoteAhead = observation.Ahead
		}
		info.CanMaterialize = row.Kind == "branch" && info.Branch != ""
	}
	return info
}

func allRemoteFleetObservationsPrimary(observations []fleet.Observation, currentHost string) bool {
	found := false
	for _, observation := range observations {
		hostID := strings.TrimSpace(observation.HostID)
		if hostID == "" || hostID == currentHost {
			continue
		}
		found = true
		if !observation.IsMain {
			return false
		}
	}
	return found
}

func fleetDisplayHosts(observations []fleet.Observation, currentHost string, local bool) []string {
	seen := make(map[string]struct{}, len(observations)+1)
	for _, observation := range observations {
		hostID := strings.TrimSpace(observation.HostID)
		if hostID == "" || hostID == currentHost {
			// This host's hub observation may be stale; the local flag from
			// on-disk discovery decides whether "local" is listed.
			continue
		}
		seen[hostID] = struct{}{}
	}
	if local {
		seen["local"] = struct{}{}
	}
	hosts := make([]string, 0, len(seen))
	for hostID := range seen {
		hosts = append(hosts, hostID)
	}
	sort.Strings(hosts)
	return hosts
}

func fleetMaterializeObservation(observations []fleet.Observation, currentHost string) (fleet.Observation, bool) {
	for _, observation := range observations {
		hostID := strings.TrimSpace(observation.HostID)
		if hostID != "" && hostID != currentHost {
			return observation, true
		}
	}
	return fleet.Observation{}, false
}

// CreateWorktree resolves the destination itself rather than accepting the path
// PreviewWorktree computed. A custom destination is treated as user input and
// gets environment expansion, which would turn a repository-generated name
// containing an environment reference into the referenced value.
func (b *tuiBackend) CreateWorktree(
	ctx context.Context,
	row dashboard.Row,
	branch string,
	source string,
) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if row.Entry == nil {
		return "", fmt.Errorf("no worktree selected")
	}
	manager, err := b.worktreeManager(row)
	if err != nil {
		return "", err
	}
	var setupProblems []string
	manager.QuietSetup(func(message string) { setupProblems = append(setupProblems, message) })
	var path string
	err = b.runProjectOperation(ctx, row.Entry.Path, false, nil, func() error {
		opts := worktree.CreateOptions{Branch: branch, NewBranch: source == ""}
		if source != "" && source != branch {
			opts.Source = source
		}
		created, mutationErr := manager.Create(ctx, opts)
		path = created.Path
		return mutationErr
	})
	if err != nil {
		return "", err
	}
	publishTUIFleetBestEffort(ctx, b.cfg)
	if len(setupProblems) > 0 {
		return path, &createdWithSetupProblemsError{branch: branch, problems: setupProblems}
	}
	return path, nil
}

func observeTUIProjectGuard(
	ctx context.Context,
	repositoryPath string,
	required bool,
	expectedIdentities []string,
) (*guardedProjectOperation, error) {
	mainPath, err := git.NewWithContext(ctx, repositoryPath).GetMainRepositoryPath()
	if err != nil {
		return nil, fmt.Errorf("resolve selected repository root: %w", err)
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return nil, err
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return nil, err
	}
	if required {
		return observeRequiredGuardedProjectOperation(
			ctx, home, mainPath, expansion, expectedIdentities...,
		)
	}
	return observeGuardedProjectOperation(ctx, home, mainPath, expansion)
}

func runTUIProjectOperation(
	ctx context.Context,
	repositoryPath string,
	required bool,
	expectedIdentities []string,
	mutation func() error,
) error {
	guard, err := observeTUIProjectGuard(
		ctx, repositoryPath, required, expectedIdentities,
	)
	if err != nil {
		return err
	}
	return guard.run(ctx, mutation)
}

func (b *tuiBackend) ListBranches(
	_ context.Context,
	row dashboard.Row,
) ([]models.Branch, error) {
	if row.Entry == nil {
		return nil, fmt.Errorf("no worktree selected")
	}
	return git.New(row.Entry.Path).ListAvailableBranches()
}

func (b *tuiBackend) PreviewWorktree(row dashboard.Row, branch string) (dashboard.Row, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if row.Entry == nil {
		return dashboard.Row{}, fmt.Errorf("no worktree selected")
	}
	manager, err := b.worktreeManager(row)
	if err != nil {
		return dashboard.Row{}, err
	}
	worktreePath, err := manager.PreparePath("", branch)
	if err != nil {
		return dashboard.Row{}, err
	}

	entry := *row.Entry
	entry.Branch = branch
	entry.Path = worktreePath
	entry.CommitHash = ""
	entry.IsMain = false
	entry.CreatedAt = time.Time{}
	entry.Generation = ""
	return dashboard.Row{
		Entry:  &entry,
		Status: unknownStatusForEntry(&entry),
	}, nil
}

func (b *tuiBackend) worktreeManager(row dashboard.Row) (*worktree.Manager, error) {
	repositoryGit := git.New(row.Entry.Path)
	repoRoot, err := repositoryGit.GetMainRepositoryPath()
	if err != nil {
		return nil, fmt.Errorf("resolve selected repository root: %w", err)
	}
	cfg, err := b.loadTargetConfig(repoRoot, false)
	if err != nil {
		return nil, fmt.Errorf("load selected repository config: %w", err)
	}
	return worktree.New(repositoryGit, cfg), nil
}

func (b *tuiBackend) MaterializeWorktree(ctx context.Context, row dashboard.Row) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if row.Fleet == nil {
		return "", fmt.Errorf("no fleet worktree selected")
	}
	if row.Fleet.Local {
		return "", fmt.Errorf("worktree already synced")
	}
	if row.Fleet.Kind != "branch" || strings.TrimSpace(row.Fleet.Branch) == "" {
		return "", fmt.Errorf("only branch worktrees can be synced")
	}
	project, ok := b.projectForFleetInfo(row.Fleet)
	if !ok {
		return "", fmt.Errorf("no local project configured for %s", row.Fleet.ProjectIdentity)
	}
	var path string
	err := b.runProjectOperation(
		ctx,
		project.Path,
		true,
		[]string{row.Fleet.ProjectIdentity, project.Repository},
		func() error {
			var mutationErr error
			path, mutationErr = b.materializeWorktree(ctx, row, project)
			return mutationErr
		},
	)
	if err != nil {
		return "", err
	}
	publishTUIFleetBestEffort(ctx, b.cfg)
	return path, nil
}

func (b *tuiBackend) materializeWorktree(
	ctx context.Context,
	row dashboard.Row,
	project models.Project,
) (string, error) {
	repo := git.New(project.Path)
	branchExisted := localBranchExists(ctx, repo, row.Fleet.Branch)
	cfg, err := b.loadTargetConfig(project.Path, false)
	if err != nil {
		return "", fmt.Errorf("load selected project config: %w", err)
	}
	manager := worktree.New(repo, cfg)
	opts := worktree.CreateOptions{Branch: row.Fleet.Branch, RequireGeneration: true, SkipSetup: true}
	if !branchExisted {
		opts.Source, err = resolveFetchedRemoteSource(repo, row.Fleet.Branch)
	} else if err := fastForwardToHubHead(ctx, repo, project.Path, credentials.ProtectedNames(cfg), row.Fleet); err != nil {
		return "", err
	}
	var created shared.CreateResult
	if err == nil {
		created, err = manager.Create(ctx, opts)
	}
	if err != nil {
		syncErr := fmt.Errorf(
			"could not sync %s: branch must exist locally or on a fetched remote; push or fetch it first: %w",
			row.Fleet.Branch,
			err,
		)
		return "", syncErr
	}
	if err := verifyMaterializedHead(ctx, created.Path, row.Fleet); err != nil {
		return "", rollbackMaterialization(ctx, created, err)
	}
	return created.Path, nil
}

// fastForwardToHubHead moves an old local branch to the head that the hub
// reported. It never moves a branch that has commits of its own, and says what
// to do when the branch cannot reach that head.
func fastForwardToHubHead(ctx context.Context, repo *git.Git, path string, protectedNames []string, info *dashboard.FleetInfo) error {
	want := strings.TrimSpace(info.RemoteHead)
	if want == "" {
		return nil
	}
	if _, err := repo.RunWithContext(ctx, "cat-file", "-e", want+"^{commit}"); err != nil {
		return fmt.Errorf(
			"could not sync %s: commit %s from %s is not in this repository; push it there, run git fetch in %s, and sync again",
			info.Branch, shortCommit(want), info.MaterializeHost, path,
		)
	}
	repository, err := repo.WorktreeRepository(ctx, protectedNames)
	if err != nil {
		return fmt.Errorf("could not sync %s: %w", info.Branch, err)
	}
	if err := repository.WithLock(ctx, func(scope *shared.Scope) error {
		return scope.SyncBase(ctx, shared.BaseSyncRequest{Branch: info.Branch, SourceRef: want})
	}); err != nil {
		return fmt.Errorf("could not sync %s: %w", info.Branch, err)
	}
	// Creation explains a branch that did not move because it is checked out.
	if _, err := repo.RunWithContext(ctx, "merge-base", "--is-ancestor", "refs/heads/"+info.Branch, want); err != nil {
		return fmt.Errorf(
			"could not sync %s: your local branch has commits that %s does not have; run kwt add %s in %s, then merge or rebase",
			info.Branch, info.MaterializeHost, info.Branch, path,
		)
	}
	return nil
}

func resolveFetchedRemoteSource(repo *git.Git, branch string) (string, error) {
	branches, err := repo.ListAvailableBranches()
	if err != nil {
		return "", fmt.Errorf("list fetched branches: %w", err)
	}
	var source string
	for _, candidate := range branches {
		if !candidate.IsRemote || candidate.Name != branch {
			continue
		}
		if source != "" {
			return "", fmt.Errorf(
				"branch %s matches multiple fetched remotes",
				branch,
			)
		}
		source = candidate.Source
	}
	if source == "" {
		return "", fmt.Errorf(
			"branch %s has no matching fetched remote",
			branch,
		)
	}
	return source, nil
}

func verifyMaterializedHead(ctx context.Context, path string, info *dashboard.FleetInfo) error {
	if info == nil || strings.TrimSpace(info.RemoteHead) == "" {
		return nil
	}
	want := strings.TrimSpace(info.RemoteHead)
	got, err := git.New(path).RunWithContext(ctx, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("could not verify synced head for %s; push or fetch it first: %w", info.Branch, err)
	}
	got = strings.TrimSpace(got)
	if strings.EqualFold(got, want) {
		return nil
	}
	return fmt.Errorf("synced %s at %s, but hub reported head %s; push or fetch the reported commit first", info.Branch, shortCommit(got), shortCommit(want))
}

func rollbackMaterialization(ctx context.Context, created shared.CreateResult, verificationErr error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := created.Rollback(cleanupCtx, managed.RollbackFreshOwned); err != nil {
		return errors.Join(verificationErr, fmt.Errorf("failed to remove rejected worktree or its auto-created branch: %w", err))
	}
	reg, err := registry.New()
	if err != nil {
		return errors.Join(verificationErr, fmt.Errorf("worktree removed, but failed to open registry: %w", err))
	}
	if _, err := reg.UnregisterIfGeneration(created.Path, created.IdentityValue); err != nil {
		return errors.Join(verificationErr, fmt.Errorf("worktree removed, but failed to unregister it: %w", err))
	}
	return verificationErr
}

func localBranchExists(ctx context.Context, g *git.Git, branch string) bool {
	_, err := g.RunWithContext(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func shortCommit(commit string) string {
	commit = strings.TrimSpace(commit)
	if len(commit) > 12 {
		return commit[:12]
	}
	if commit == "" {
		return "unknown"
	}
	return commit
}

func publishTUIFleetBestEffort(ctx context.Context, cfg *models.Config) {
	if cfg == nil || !cfg.Fleet.Enabled {
		return
	}
	var publishWarning bytes.Buffer
	_ = hub.PublishBestEffort(ctx, cfg, hub.NewManifestBuilder(), &publishWarning)
}

func (b *tuiBackend) projectForFleetInfo(info *dashboard.FleetInfo) (models.Project, bool) {
	if b == nil || b.cfg == nil || info == nil {
		return models.Project{}, false
	}
	projectIdentity := strings.TrimSpace(info.ProjectIdentity)
	if projectIdentity == "" {
		return models.Project{}, false
	}
	for _, project := range b.cfg.Projects {
		if strings.TrimSpace(project.Path) == "" {
			continue
		}
		if sameRepositoryIdentity(project.Repository, projectIdentity) {
			return project, true
		}
	}
	return models.Project{}, false
}

// equalRepositoryIdentity compares two repository identities with the host-aware
// fold. A plain EqualFold would let a case-sensitive server's two repositories
// match each other, and this decides which checkout a mutation runs against.
func equalRepositoryIdentity(left string, right string) bool {
	if left == "" || right == "" {
		return false
	}
	return lifecycle.EqualProjectIdentity(left, right)
}

func sameRepositoryIdentity(left string, right string) bool {
	if equalRepositoryIdentity(left, right) {
		return true
	}
	normalizedLeft, leftErr := fleet.NormalizeRepositoryIdentity(left)
	normalizedRight, rightErr := fleet.NormalizeRepositoryIdentity(right)
	return leftErr == nil && rightErr == nil &&
		equalRepositoryIdentity(normalizedLeft, normalizedRight)
}

func (b *tuiBackend) RemoveWorktree(ctx context.Context, row dashboard.Row, force bool, confirmed dashboard.SessionDeletion) error {
	operation, err := b.prepareRemoval(ctx, row, force)
	if err != nil {
		return err
	}
	operation.confirmed = confirmed
	return operation.run(ctx)
}

func (b *tuiBackend) prepareRemoval(
	ctx context.Context,
	row dashboard.Row,
	force bool,
) (tuiRemovalOperation, error) {
	if row.Entry == nil {
		return tuiRemovalOperation{}, fmt.Errorf("no worktree selected")
	}
	if row.Entry.IsMain {
		return tuiRemovalOperation{}, fmt.Errorf("refusing to remove a main worktree")
	}
	generation := row.Entry.Generation
	if strings.TrimSpace(generation) == "" {
		return tuiRemovalOperation{}, fmt.Errorf("worktree generation unavailable; refresh before removing")
	}
	branch := strings.TrimSpace(row.Entry.Branch)
	head := strings.TrimSpace(row.Entry.CommitHash)
	if force && (branch == "" || head == "") {
		return tuiRemovalOperation{}, fmt.Errorf("worktree checkout unavailable; refresh before removing")
	}
	b.mu.Lock()
	var cfg *models.Config
	if b.cfg != nil {
		cfg = cloneTUIConfig(b.cfg)
	}
	resolveRemovalRoot := b.resolveRemovalRoot
	removeWorktree := b.removeWorktree
	liveEndpoints := b.liveEndpoints
	cleanupEndpoint := b.cleanupEndpoint
	killProtectedEndpoint := b.killProtectedEndpoint
	b.mu.Unlock()

	repoRoot, err := resolveRemovalRoot(ctx, row, cfg)
	if err != nil {
		return tuiRemovalOperation{}, err
	}
	return tuiRemovalOperation{
		request: kwt.RemovalRequest{
			RepositoryPath: repoRoot,
			Path:           row.Entry.Path, ExpectedGeneration: generation,
			ExpectedBranch: branch, ExpectedHead: head, DiscardChanges: force,
			ProcessCheckLast: closesWithDeletion(row),
		},
		row: row, endpointRequest: removalEndpointRequest(row), config: cfg,
		remove: removeWorktree, liveEndpoints: liveEndpoints,
		cleanupEndpoint:       cleanupEndpoint,
		killProtectedEndpoint: killProtectedEndpoint,
		sessionPanes:          *b.sessionPanes.Load(),
		killSession:           b.KillSession,
	}, nil
}

func cloneTUIConfig(value *models.Config) *models.Config {
	if value == nil {
		return nil
	}
	copyConfig := *value
	copyConfig.Agents = maps.Clone(value.Agents)
	copyConfig.Projects = slices.Clone(value.Projects)
	copyConfig.Workspaces = slices.Clone(value.Workspaces)
	copyConfig.RepositorySettings = slices.Clone(value.RepositorySettings)
	for index := range copyConfig.RepositorySettings {
		copyConfig.RepositorySettings[index].SetupCommands = slices.Clone(value.RepositorySettings[index].SetupCommands)
		copyConfig.RepositorySettings[index].CopyFiles = slices.Clone(value.RepositorySettings[index].CopyFiles)
	}
	copyConfig.Layouts.Presets = slices.Clone(value.Layouts.Presets)
	for index := range copyConfig.Layouts.Presets {
		copyConfig.Layouts.Presets[index].Panes = slices.Clone(value.Layouts.Presets[index].Panes)
	}
	copyConfig.Naming.SanitizeChars = maps.Clone(value.Naming.SanitizeChars)
	return &copyConfig
}

func (operation tuiRemovalOperation) run(ctx context.Context) error {
	result, removalErr := operation.remove(ctx, operation.request)
	sessionClosed := false
	var closeErr error
	if !result.WorktreeRemoved && lifecycle.OnlyProcessesBlockRemoval(removalErr) {
		sessionClosed, closeErr = operation.closeBlockingSession(ctx)
		if sessionClosed {
			result, removalErr = operation.remove(ctx, operation.request)
		}
	}
	if removalErr != nil && !result.WorktreeRemoved {
		dirtyConflict := strings.Contains(
			removalErr.Error(), "contains modified or untracked files",
		) || strings.Contains(removalErr.Error(), "has local changes") ||
			removalRefusalReason(removalErr) == string(shared.ReasonDirty)
		refreshRequired := sessionClosed || daemonctl.MutationRequiresRefresh(removalErr) ||
			service.IsCode(removalErr, service.Conflict) || dirtyConflict
		if refreshRequired {
			publishTUIFleetBestEffort(ctx, operation.config)
		}
		if dirtyConflict {
			removalErr = errors.New("worktree has uncommitted changes")
		}
		removalErr = explainRemovalRefusal(ctx, removalErr, operation.endpointRequest, operation.liveEndpoints)
		if sessionClosed {
			removalErr = fmt.Errorf("its session was closed, but the worktree was not deleted: %w", removalErr)
		}
		removalErr = errors.Join(removalErr, closeErr)
		if refreshRequired {
			return &tuiRemovalRefreshRequiredError{err: removalErr}
		}
		return removalErr
	}

	joinedErr := errors.Join(removalErr, closeErr, operation.stopSessions(ctx))
	publishTUIFleetBestEffort(ctx, operation.config)
	if joinedErr != nil && result.WorktreeRemoved {
		return &removedWorktreeCleanupError{err: joinedErr}
	}
	return joinedErr
}

// stopSessions stops every session that belongs to the removed worktree, except
// the one that this dashboard runs in.
func (operation tuiRemovalOperation) stopSessions(ctx context.Context) error {
	endpoints, cleanupErr := removalEndpointsWith(ctx, operation.row, operation.endpointRequest, operation.liveEndpoints)
	for _, endpoint := range endpoints {
		if operation.holdsDashboard(ctx, endpoint) {
			continue
		}
		var err error
		if endpoint.Protected {
			err = operation.killProtectedEndpoint(ctx, endpoint.Endpoint, operation.endpointRequest)
		} else {
			err = operation.cleanupEndpoint(ctx, endpoint.Endpoint, operation.endpointRequest)
		}
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf(
				"stop tmux session %q: %w",
				endpoint.Endpoint.SessionName,
				err,
			))
		}
	}
	return cleanupErr
}

func removalEndpointRequest(row dashboard.Row) workspaceRuntime.Request {
	sessionName := strings.TrimSpace(row.SessionName)
	if sessionName == "" {
		sessionName = strings.TrimSpace(row.Endpoint.SessionName)
	}
	if sessionName == "" && row.Entry != nil {
		sessionName = strings.TrimSpace(row.Entry.Endpoint.SessionName)
	}
	return workspaceRuntime.Request{
		SessionName:         sessionName,
		WorkspacePath:       row.Entry.Path,
		WorkspaceGeneration: row.Entry.Generation,
	}
}

func removalEndpointsWith(
	ctx context.Context,
	row dashboard.Row,
	request workspaceRuntime.Request,
	liveEndpoints func(context.Context, workspaceRuntime.Request) ([]workspaceRuntime.Endpoint, error),
) ([]tuiRemovalEndpoint, error) {
	removalEndpoints := make([]tuiRemovalEndpoint, 0, 3)
	protectedEndpoint := row.Endpoint
	if row.Entry.Protected &&
		strings.TrimSpace(protectedEndpoint.SocketName) != "" &&
		strings.TrimSpace(protectedEndpoint.SessionName) != "" {
		removalEndpoints = append(removalEndpoints, tuiRemovalEndpoint{
			Endpoint:  protectedEndpoint,
			Protected: true,
		})
	}
	endpoints, err := liveEndpoints(ctx, request)
	if err != nil {
		return removalEndpoints, fmt.Errorf("inspect workspace tmux sessions: %w", err)
	}
	for _, endpoint := range endpoints {
		removalEndpoints = append(removalEndpoints, tuiRemovalEndpoint{
			Endpoint: endpoint,
		})
	}
	return removalEndpoints, nil
}

func (b *tuiBackend) killProtectedTUIEndpoint(
	ctx context.Context,
	endpoint workspaceRuntime.Endpoint,
	request workspaceRuntime.Request,
) error {
	b.mu.Lock()
	protectedNames := append([]string(nil), b.protectedNames...)
	b.mu.Unlock()
	request.SessionName = endpoint.SessionName
	err := tmux.KillProtectedWorkspaceSessionsIfMatchingContext(
		ctx,
		endpoint.SocketName,
		protectedNames,
		os.Getenv("TMUX_TMPDIR"),
		request.Tmux(),
	)
	if errors.Is(err, exec.ErrNotFound) {
		return nil
	}
	return err
}

func (b *tuiBackend) repositoryRootForRow(row dashboard.Row) (string, error) {
	return repositoryRootForRowWithConfig(context.Background(), row, b.cfg)
}

func repositoryRootForRowWithConfig(
	ctx context.Context,
	row dashboard.Row,
	cfg *models.Config,
) (string, error) {
	if row.Entry == nil {
		return "", fmt.Errorf("no worktree selected")
	}

	repoRoot, err := git.NewWithContext(ctx, row.Entry.Path).GetMainRepositoryPath()
	if err == nil {
		if identityErr := validateRepositoryRootForRowWithConfig(
			ctx,
			repoRoot,
			row,
			cfg,
		); identityErr != nil {
			return "", identityErr
		}
		return repoRoot, nil
	}
	directErr := err

	if cfg != nil {
		for _, project := range cfg.Projects {
			if !projectMatchesRow(project, row) {
				continue
			}
			repoRoot, err := git.NewWithContext(ctx, project.Path).GetMainRepositoryPath()
			if err == nil {
				if identityErr := validateRepositoryRootForRowWithConfig(
					ctx,
					repoRoot,
					row,
					cfg,
				); identityErr != nil {
					return "", identityErr
				}
				return repoRoot, nil
			}
		}
	}

	return "", fmt.Errorf("failed to find repository root: %w", directErr)
}

func validateRepositoryRootForRowWithConfig(
	ctx context.Context,
	repoRoot string,
	row dashboard.Row,
	cfg *models.Config,
) error {
	if row.Entry == nil || len(rowRepositoryIdentityCandidates(
		row.Entry.RepositoryInfo,
	)) == 0 {
		return nil
	}
	if cfg != nil {
		for _, project := range cfg.Projects {
			if !projectMatchesRow(project, row) {
				continue
			}
			projectRoot, err := git.NewWithContext(ctx, project.Path).GetMainRepositoryPath()
			if err == nil &&
				utils.PathKey(projectRoot) == utils.PathKey(repoRoot) {
				return nil
			}
		}
	}

	var projects []models.Project
	if cfg != nil {
		projects = cfg.Projects
	}
	liveInfo, err := worktree.RepositoryInfoWithProjects(
		git.NewWithContext(ctx, repoRoot),
		projects,
	)
	if err == nil {
		for _, candidate := range rowRepositoryIdentityCandidates(
			row.Entry.RepositoryInfo,
		) {
			if sameRepositoryIdentity(liveInfo.FullPath, candidate) {
				return nil
			}
		}
	}
	return fmt.Errorf(
		"repository identity changed for %s; refresh before removing",
		row.Entry.Path,
	)
}

func projectMatchesRow(project models.Project, row dashboard.Row) bool {
	if project.Path == "" || row.Entry == nil || row.Entry.RepositoryInfo == nil {
		return false
	}

	info := row.Entry.RepositoryInfo
	stableCandidates := rowRepositoryIdentityCandidates(info)
	for _, candidate := range stableCandidates {
		if equalRepositoryIdentity(project.Repository, candidate) {
			return true
		}
	}
	if len(stableCandidates) > 0 {
		return false
	}
	// Below here the row has no stable identity, so these compare bare
	// repository names rather than identities; host case-sensitivity does not
	// apply to a name with no host attached.
	if project.Repository != "" && info.Repository != "" && strings.EqualFold(project.Repository, info.Repository) {
		return true
	}
	return project.Name != "" && strings.EqualFold(project.Name, info.Repository)
}

func rowRepositoryIdentityCandidates(info *url.RepositoryInfo) []string {
	if info == nil {
		return nil
	}
	var candidates []string
	if info.FullPath != "" {
		candidates = append(candidates, info.FullPath)
	}
	if info.Host != "" && info.Owner != "" && info.Repository != "" {
		candidates = append(candidates, path.Join(info.Host, info.Owner, info.Repository))
	}
	return candidates
}

func samePath(a string, b string) bool {
	a = cleanComparablePath(a)
	b = cleanComparablePath(b)
	return a == b
}

func cleanComparablePath(path string) string {
	return utils.PathKey(path)
}

func (b *tuiBackend) KillSession(row dashboard.Row) error {
	b.mu.Lock()
	cleanupEndpoint := b.cleanupEndpoint
	killProtectedEndpoint := b.killProtectedEndpoint
	sessions := b.workspaceSessions
	b.mu.Unlock()
	request, err := killEndpointRequest(row)
	if err != nil {
		return err
	}
	endpoint := row.Endpoint
	if endpoint.SessionName == "" {
		endpoint.SessionName = request.SessionName
	}
	if row.Entry != nil && row.Entry.Protected && endpoint.SocketName != "" {
		return killProtectedEndpoint(context.Background(), endpoint, request)
	}
	kill := func() error { return cleanupEndpoint(context.Background(), endpoint, request) }
	if endpoint.IsCore() {
		return kill()
	}
	inspect := func() (tmux.SessionInstance, error) {
		return sessions.InspectTmuxSession(context.Background(), endpoint)
	}
	var warning error
	err = killAndForgetSession(context.Background(), endpoint.SocketName, inspect, kill, func(err error) { warning = err })
	if err == nil && warning != nil {
		return &tuiRemovalRefreshRequiredError{err: warning}
	}
	return err
}

func killEndpointRequest(row dashboard.Row) (workspaceRuntime.Request, error) {
	sessionName := strings.TrimSpace(row.SessionName)
	if sessionName == "" {
		sessionName = strings.TrimSpace(row.Endpoint.SessionName)
	}
	if sessionName == "" {
		return workspaceRuntime.Request{}, fmt.Errorf("no live workspace")
	}
	request := workspaceRuntime.Request{SessionName: sessionName}
	switch {
	case row.Entry != nil:
		request.WorkspacePath = row.Entry.Path
		request.WorkspaceGeneration = row.Entry.Generation
	case row.Workspace != nil:
		request.WorkspacePath = row.Workspace.Path
	default:
		return workspaceRuntime.Request{}, fmt.Errorf("no worktree selected")
	}
	return request, nil
}

func (b *tuiBackend) OpenResident(
	ctx context.Context,
	row dashboard.Row,
	layoutName string,
) (*exec.Cmd, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	endpoint, err := b.establishWorkspaceEndpoint(ctx, row, layoutName, false)
	if err != nil {
		return nil, err
	}
	return b.prepareResidentAttach(ctx, endpoint)
}

func (b *tuiBackend) OpenExistingResident(
	ctx context.Context,
	row dashboard.Row,
) (*exec.Cmd, error) {
	b.mu.Lock()
	resolveLive := b.resolveLive
	prepare := b.prepareResidentAttach
	b.mu.Unlock()
	endpoint, err := resolveExistingWorkspaceEndpoint(ctx, row, resolveLive)
	if err != nil {
		return nil, err
	}
	return prepare(ctx, endpoint)
}

func (b *tuiBackend) AttachOutsideTmux(ctx context.Context, row dashboard.Row, layoutName string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attachWorkspace(ctx, row, layoutName, config.StdinInteractive())
}

func (b *tuiBackend) AttachExistingOutsideTmux(ctx context.Context, row dashboard.Row) error {
	b.mu.Lock()
	resolveLive := b.resolveLive
	attach := b.attachSession
	b.mu.Unlock()
	endpoint, err := resolveExistingWorkspaceEndpoint(ctx, row, resolveLive)
	if err != nil {
		return err
	}
	return attach(ctx, endpoint)
}

func resolveExistingWorkspaceEndpoint(
	ctx context.Context,
	row dashboard.Row,
	resolveLive func(context.Context, workspaceRuntime.Request) (workspaceRuntime.Endpoint, error),
) (workspaceRuntime.Endpoint, error) {
	if row.Entry == nil && row.Workspace == nil {
		return workspaceRuntime.Endpoint{}, fmt.Errorf("no worktree selected")
	}
	generation := ""
	if row.Entry != nil {
		generation = row.Entry.Generation
	}
	workspacePath := rowPaneRoot(row)
	if err := rejectProtectedWorkspaceOpen(ctx, workspacePath, generation); err != nil {
		return workspaceRuntime.Endpoint{}, err
	}
	if row.SessionName == "" {
		return workspaceRuntime.Endpoint{}, fmt.Errorf("cached workspace has no session name")
	}
	if resolveLive == nil {
		return workspaceRuntime.Endpoint{}, fmt.Errorf("live workspace resolver is unavailable")
	}
	endpoint, err := resolveLive(ctx, workspaceRuntime.Request{
		SessionName:         row.SessionName,
		WorkspacePath:       workspacePath,
		WorkspaceGeneration: generation,
	})
	if err != nil {
		return workspaceRuntime.Endpoint{}, err
	}
	if row.Endpoint.IsCore() && (!endpoint.IsCore() || endpoint.Address != row.Endpoint.Address || endpoint.CreatedMS != row.Endpoint.CreatedMS) {
		return workspaceRuntime.Endpoint{}, fmt.Errorf("cached Core workspace was replaced; refresh before attaching")
	}
	if row.Entry != nil && generation != "" && !canOpenWithoutLock(ctx, workspacePath, generation) {
		err := runGuardedWorktreeOperation(ctx, workspacePath, func(mainPath string, _ []models.Project) error {
			return withCurrentWorktreeIdentity(ctx, mainPath, workspacePath, generation, func() error {
				return recordOpenedWorktree(ctx, workspacePath, generation)
			})
		})
		if err != nil {
			return workspaceRuntime.Endpoint{}, err
		}
	}

	return endpoint, nil
}

// LayoutNames returns the names the TUI layout cycler offers: the reserved
// blank session first, then the configured presets.
func (b *tuiBackend) LayoutNames() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	names := make([]string, 0, len(b.cfg.Layouts.Presets)+1)
	names = append(names, tmux.BlankLayoutName)
	for _, layout := range b.cfg.Layouts.Presets {
		names = append(names, layout.Name)
	}
	return names
}

func (b *tuiBackend) AttachesResident() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cfg.Workspace.UsesCore() || os.Getenv("TMUX") != ""
}

func (b *tuiBackend) attachWorkspace(
	ctx context.Context,
	row dashboard.Row,
	layoutName string,
	interactive bool,
) error {
	endpoint, err := b.establishWorkspaceEndpoint(ctx, row, layoutName, interactive)
	if err != nil {
		return err
	}
	return b.attachSession(ctx, endpoint)
}

func (b *tuiBackend) establishWorkspaceEndpoint(
	ctx context.Context,
	row dashboard.Row,
	layoutName string,
	interactive bool,
) (workspaceRuntime.Endpoint, error) {
	if row.Entry == nil && row.Workspace == nil {
		return workspaceRuntime.Endpoint{}, fmt.Errorf("no worktree selected")
	}
	generation := ""
	if row.Entry != nil {
		generation = row.Entry.Generation
	}
	if err := rejectProtectedWorkspaceOpen(ctx, rowPaneRoot(row), generation); err != nil {
		return workspaceRuntime.Endpoint{}, err
	}
	layout, err := b.resolveLayout(row, layoutName, interactive)
	if err != nil {
		return workspaceRuntime.Endpoint{}, err
	}
	if err := workspaceRuntime.ValidateLayout(b.cfg, layout); err != nil {
		return workspaceRuntime.Endpoint{}, err
	}
	if row.Entry == nil {
		sessionName, err := b.sessionName(row)
		if err != nil {
			return workspaceRuntime.Endpoint{}, err
		}
		var endpoint workspaceRuntime.Endpoint
		existing, err := openWithoutDirectory(rowPaneRoot(row), func() (*workspaceRuntime.Endpoint, error) {
			request := workspaceRuntime.Request{SessionName: sessionName, WorkspacePath: rowPaneRoot(row)}
			live, err := b.liveEndpoints(ctx, request)
			if err == nil && len(live) == 0 {
				return nil, nil
			}
			var endpoint workspaceRuntime.Endpoint
			if err == nil {
				endpoint, err = b.resolveLive(ctx, request)
			}
			if err != nil {
				return nil, fmt.Errorf("directory workspace folder %s is missing, and its session could not be read: %w", rowPaneRoot(row), err)
			}
			return &endpoint, nil
		})
		if err != nil {
			return workspaceRuntime.Endpoint{}, err
		}
		if existing != nil {
			return *existing, nil
		}
		err = runDirectorySessionEstablishment(ctx, b.cfg, rowPaneRoot(row), func(containingGeneration string) error {
			var establishErr error
			endpoint, establishErr = b.ensureDirectory(ctx, sessionName, rowPaneRoot(row), containingGeneration, layout)
			return establishErr
		})
		if err != nil {
			return workspaceRuntime.Endpoint{}, err
		}
		return endpoint, nil
	}
	if row.SessionLive && generation != "" && canOpenWithoutLock(ctx, row.Entry.Path, generation) {
		// Removing another worktree can hold the project lock for a long time, and
		// a running session needs it only when there is something to record.
		live, err := b.repairLive(ctx, workspaceRuntime.Request{
			SessionName: row.SessionName, WorkspacePath: row.Entry.Path, WorkspaceGeneration: generation,
		})
		if err == nil {
			return live, nil
		}
	}
	var endpoint workspaceRuntime.Endpoint
	_, err = runWorktreeSessionEstablishment(
		ctx,
		row.Entry.Path,
		row.Entry.Generation,
		b.protectedNames,
		func(sessionName string) error {
			var establishErr error
			endpoint, establishErr = b.ensureWorktree(
				ctx, sessionName, row.Entry.Path, row.Entry.Generation, layout,
			)
			if establishErr == nil {
				establishErr = recordOpenedWorktree(ctx, row.Entry.Path, row.Entry.Generation)
			}
			return establishErr
		},
	)
	if err != nil {
		return workspaceRuntime.Endpoint{}, err
	}
	return endpoint, nil
}

func directoryEstablisher(sessions *workspaceRuntime.Sessions) func(context.Context, string, string, string, models.Layout) (workspaceRuntime.Endpoint, error) {
	return func(ctx context.Context, name, path, containingGeneration string, layout models.Layout) (workspaceRuntime.Endpoint, error) {
		return sessions.EstablishDirectory(ctx, name, "", path, containingGeneration, layout)
	}
}

func rowPaneRoot(row dashboard.Row) string {
	if row.Workspace != nil {
		return row.Workspace.Path
	}
	if row.Entry != nil {
		return row.Entry.Path
	}
	return ""
}

func (b *tuiBackend) resolveLayout(row dashboard.Row, layoutName string, interactive bool) (models.Layout, error) {
	if row.Workspace != nil {
		return resolveDirectoryWorkspaceLayout(
			b.cfg,
			models.Workspace{
				Name: row.Workspace.Name,
				Path: row.Workspace.Path,
			},
			layoutName,
			false,
			nil,
			interactive,
		)
	}
	var layout models.Layout
	var err error
	if layoutName != "" {
		layout, err = tmux.ResolveLayout(b.cfg.Layouts, layoutName, false, "", nil)
	} else {
		layoutRoot, rootErr := b.repositoryRootForRow(row)
		if rootErr != nil {
			return models.Layout{}, rootErr
		}
		var targetDefault string
		targetDefault, err = config.LoadRepoLayoutDefault(layoutRoot, interactive)
		if err != nil {
			return models.Layout{}, err
		}
		layout, err = tmux.ResolveLayout(b.cfg.Layouts, "", false, targetDefault, nil)
	}
	if err != nil {
		return models.Layout{}, err
	}
	return tmux.ResolvePaneCommands(layout, b.cfg.Agents)
}

func (b *tuiBackend) sessionName(row dashboard.Row) (string, error) {
	if row.Workspace != nil {
		return tmux.DirWorkspaceSessionName(row.Workspace.Name, row.Workspace.Path), nil
	}
	if row.SessionName != "" {
		return row.SessionName, nil
	}
	if row.Entry == nil || row.Entry.RepositoryInfo == nil {
		return "", fmt.Errorf("could not resolve repository info for %s", rowPathForHandoff(row))
	}
	return tmux.WorkspaceSessionName(row.Entry.RepositoryInfo, row.Entry.Branch, row.Entry.Path), nil
}

func (b *tuiBackend) UnregisterWorkspace(row dashboard.Row) error {
	if row.Workspace == nil {
		return fmt.Errorf("no workspace selected")
	}
	// The TUI runs this concurrently with the load commands, which read
	// cfg.Workspaces to build workspace rows and write the config file when
	// they register the launch directory.
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.unregisterWorkspace(row.Workspace.Name); err != nil {
		return err
	}
	if b.cfg != nil {
		// A new slice, not a filter in place: rewriting the backing array is
		// what turns a concurrent read into duplicated rows.
		kept := make([]models.Workspace, 0, len(b.cfg.Workspaces))
		for _, workspace := range b.cfg.Workspaces {
			if !samePath(workspace.Path, row.Workspace.Path) {
				kept = append(kept, workspace)
			}
		}
		b.cfg.Workspaces = kept
	}
	return nil
}

func unknownStatusForEntry(entry *discovery.GlobalWorktreeEntry) *models.WorktreeStatus {
	repo := ""
	if entry.RepositoryInfo != nil {
		repo = entry.RepositoryInfo.Repository
	}
	return &models.WorktreeStatus{
		Path:       entry.Path,
		Branch:     entry.Branch,
		Repository: repo,
		Status:     models.WorktreeStatusUnknown,
	}
}
