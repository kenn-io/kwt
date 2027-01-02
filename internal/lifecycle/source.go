package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/tmux"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	internalworktree "go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

const maxDashboardRepositoryScans = 8

type repositoryScanResult struct {
	entries []Entry
	err     error
}

type SourceOptions struct {
	Home                     string
	resolveWorkspaceSessions func(
		context.Context,
		*models.Config,
		tmux.WorkspaceSessionsOptions,
		[]workspaceRuntime.Request,
	) ([]workspaceRuntime.Resolution, error)
}

type currentSource struct {
	home                     string
	workspaceSessions        *tmux.WorkspaceSessionsOptions
	resolveWorkspaceSessions func(
		context.Context,
		*models.Config,
		tmux.WorkspaceSessionsOptions,
		[]workspaceRuntime.Request,
	) ([]workspaceRuntime.Resolution, error)
}

func NewSource(options SourceOptions) Source {
	return &currentSource{
		home:                     options.Home,
		resolveWorkspaceSessions: options.resolveWorkspaceSessions,
	}
}

func (s *currentSource) Load(ctx context.Context, request Request) (result Result, err error) {
	defer func() {
		err = classifyInventoryError(err)
		result.Snapshot.Config = withoutLogins(result.Snapshot.Config)
	}()
	if err := request.validate(); err != nil {
		return Result{}, service.NewError(service.InvalidRequest, err.Error(), false, nil, err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	expansion := request.Expansion
	snapshot, err := config.LoadGlobalSnapshotAtWithExpansionContext(ctx, s.home, expansion.expandPath)
	if err != nil {
		return Result{}, inventorySourceFailure("load global configuration", err)
	}
	result = Result{Snapshot: Snapshot{
		Config:     snapshot.Config,
		Workspaces: append([]models.Workspace(nil), snapshot.Config.Workspaces...),
	}}
	protectedNames := credentials.ProtectedNames(snapshot.Config)
	result.Snapshot.Projects, err = publishedProjectRegistrations(
		ctx, config.TrustStorePath(s.home), snapshot.Projects, protectedNames...,
	)
	if err != nil {
		return Result{}, inventorySourceFailure("inspect registered projects", err)
	}

	switch request.View {
	case ViewProjects:
		return result, nil
	case ViewGlobal:
		result.Snapshot.Entries, err = s.loadGlobal(ctx, snapshot.Config)
		if err != nil {
			return Result{}, inventorySourceFailure("discover global worktrees", err)
		}
	case ViewRepository:
		result, err = s.loadRepository(
			ctx, request, expansion.expandPath, result.Snapshot.Projects,
		)
		if err != nil {
			return Result{}, inventorySourceFailure("load repository inventory", err)
		}
	case ViewDashboard:
		result.Snapshot.Entries, result.Snapshot.LaunchEntries, err =
			s.loadDashboard(ctx, request, snapshot.Config)
		if err != nil {
			return Result{}, inventorySourceFailure("load dashboard inventory", err)
		}
	}
	// Core resolves protected workspaces as their own terminals, so it needs
	// provenance first. Protected tmux sockets instead replace the default
	// endpoint afterwards.
	usesCore := snapshot.Config.Workspace.UsesCore()
	if usesCore {
		if err := s.annotateProtectedSockets(ctx, false, result.Snapshot.Entries, result.Snapshot.LaunchEntries); err != nil {
			return Result{}, inventorySourceFailure("failed to read pull-request provenance", err)
		}
	}
	notes, err := s.annotateWorkspaceEndpoints(
		ctx,
		snapshot.Config,
		expansion,
		protectedNames,
		result.Snapshot.Entries,
		result.Snapshot.LaunchEntries,
	)
	if err != nil {
		return Result{}, inventorySourceFailure("inspect workspace endpoints", err)
	}
	result.Notes = append(result.Notes, notes...)
	if usesCore {
		if err := s.protectMovedImports(ctx, result.Snapshot.Entries, result.Snapshot.LaunchEntries); err != nil {
			return Result{}, inventorySourceFailure("failed to read pull-request provenance", err)
		}
	} else {
		if err := s.annotateProtectedSockets(
			ctx,
			request.IncludeProtectedSockets,
			result.Snapshot.Entries,
			result.Snapshot.LaunchEntries,
		); err != nil {
			return Result{}, inventorySourceFailure("failed to read pull-request provenance", err)
		}
	}
	return result, nil
}

func (s *currentSource) annotateWorkspaceEndpoints(
	ctx context.Context,
	cfg *models.Config,
	expansion ExpansionContext,
	stripNames []string,
	entries []Entry,
	launchEntries []Entry,
) ([]Note, error) {
	total := len(entries) + len(launchEntries)
	if total == 0 {
		return nil, nil
	}
	requests := make([]workspaceRuntime.Request, 0, total)
	for _, group := range [][]Entry{entries, launchEntries} {
		for _, entry := range group {
			requests = append(requests, workspaceRuntime.Request{
				SessionName:         entry.SessionName,
				WorkspacePath:       entry.Path,
				WorkspaceGeneration: entry.Generation,
				Protected:           entry.TmuxAttachMode == models.TmuxAttachProtected,
			})
		}
	}

	options := tmux.WorkspaceSessionsOptions{
		StripNames:              stripNames,
		DefaultServerTempDir:    expansion.Environment[normalizedEnvironmentName("TMUX_TMPDIR")],
		DefaultServerTempDirSet: true,
	}
	if s.workspaceSessions != nil {
		options = *s.workspaceSessions
	}
	var resolverDiagnostics []error
	existingReportDiagnostic := options.ReportDiagnostic
	options.ReportDiagnostic = func(err error) {
		resolverDiagnostics = append(resolverDiagnostics, err)
		if existingReportDiagnostic != nil {
			existingReportDiagnostic(err)
		}
	}
	resolve := s.resolveWorkspaceSessions
	if resolve == nil {
		resolve = func(
			ctx context.Context,
			cfg *models.Config,
			options tmux.WorkspaceSessionsOptions,
			requests []workspaceRuntime.Request,
		) ([]workspaceRuntime.Resolution, error) {
			return workspaceRuntime.New(cfg, options).ResolveAllBestEffort(ctx, requests)
		}
	}
	resolutions, err := resolve(ctx, cfg, options, requests)
	if err != nil {
		return nil, err
	}
	if len(resolutions) != total {
		return nil, fmt.Errorf(
			"workspace endpoint resolver returned %d results for %d workspaces",
			len(resolutions),
			total,
		)
	}
	notes := make([]Note, 0, len(resolverDiagnostics))
	for _, diagnostic := range resolverDiagnostics {
		notes = append(notes, Note{
			Code:    "tmux_lookup_degraded",
			Message: boundedDiagnostic(diagnostic),
		})
	}
	apply := func(group []Entry, offset int) {
		for index := range group {
			resolution := resolutions[offset+index]
			endpoint := resolution.Session.Endpoint
			group[index].SessionName = endpoint.SessionName
			group[index].SessionLive = resolution.Session.Live
			group[index].TmuxSocketName = endpoint.SocketName
			group[index].WorkspaceRuntime = endpoint.Runtime
			group[index].WorkspaceAddress = endpoint.Address
			group[index].WorkspaceCreatedMS = endpoint.CreatedMS
			group[index].TmuxAttachMode = endpoint.AttachMode()
			if resolution.Err != nil {
				code := "tmux_endpoint_degraded"
				if endpoint.IsCore() {
					code = "core_endpoint_degraded"
				}
				notes = append(notes, Note{
					Code:    code,
					Path:    group[index].Path,
					Message: boundedDiagnostic(resolution.Err),
				})
			}
		}
	}
	apply(entries, 0)
	apply(launchEntries, len(entries))
	return notes, nil
}

func inventorySourceFailure(message string, err error) error {
	if err == nil {
		return nil
	}
	var typed *service.Error
	if errors.As(err, &typed) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return service.NewError(service.InventoryFailed, message, false, nil, err)
}

func lockWaitDetails(err error, base map[string]any) (*shared.LockWaitError, map[string]any) {
	waitErr, ok := errors.AsType[*shared.LockWaitError](err)
	if !ok || waitErr.Holder == nil || waitErr.Holder.PID <= 0 {
		return nil, base
	}
	details := make(map[string]any, len(base)+2)
	for key, value := range base {
		details[key] = value
	}
	details["lock_holder_pid"] = waitErr.Holder.PID
	if waitErr.Holder.Command != "" {
		details["lock_holder_command"] = waitErr.Holder.Command
	}
	return waitErr, details
}

func classifyInventoryError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*service.Error](err); ok {
		return err
	}
	waitErr, details := lockWaitDetails(err, nil)
	if errors.Is(err, context.DeadlineExceeded) {
		return service.NewError(
			service.InventoryTimeout,
			discovery.LockWaitMessage("inventory refresh timed out", waitErr),
			true,
			details,
			err,
		)
	}
	if errors.Is(err, context.Canceled) {
		return service.NewError(
			service.InventoryFailed,
			discovery.LockWaitMessage("inventory refresh canceled", waitErr),
			true,
			details,
			err,
		)
	}
	return service.NewError(
		service.Internal, "internal failure", false, nil, err,
	)
}

func (s *currentSource) ApproveConfig(_ context.Context, approval ConfigApproval) error {
	return config.ApproveWorkingDirectory(config.Approval{
		Home: s.home, Path: approval.Path, Digest: approval.Digest,
	})
}

func (s *currentSource) loadRepository(
	ctx context.Context,
	request Request,
	expandPath func(string) (string, error),
	projects []InventoryProject,
) (Result, error) {
	policy := config.RequireInteraction
	if request.UntrustedConfig == IgnoreUntrustedConfig {
		policy = config.IgnoreUntrusted
	}
	resolved, err := config.ResolveWorkingDirectory(config.ResolveRequest{
		Home: s.home, WorkingDirectory: request.WorkingDirectory, UntrustedPolicy: policy,
		ExpandPath: expandPath,
	})
	if err != nil {
		var trust *config.TrustRequiredError
		if errors.As(err, &trust) {
			return Result{}, service.NewError(
				service.InteractionRequired,
				"repository configuration trust is required",
				false,
				map[string]any{
					"kind": "repository_config_trust", "path": trust.Path,
					"digest": trust.Digest, "size": trust.Size,
					"preview": trust.Preview, "truncated": trust.Truncated,
				},
				err,
			)
		}
		// The user must correct a config file, so the message names it.
		return Result{}, service.NewError(service.InventoryFailed, boundedDiagnostic(err), false, nil, err)
	}
	if request.ForceGlobal {
		entries, loadErr := s.loadGlobal(ctx, resolved.Config)
		return Result{Snapshot: Snapshot{
			Config: resolved.Config, Projects: projects, Entries: entries,
			Workspaces: append([]models.Workspace(nil), resolved.Config.Workspaces...),
		}, Notes: publicNotes(resolved.Notes)}, loadErr
	}

	workingDirectory, err := filepath.EvalSymlinks(request.WorkingDirectory)
	if err != nil {
		return Result{}, fmt.Errorf("resolve repository path: %w", err)
	}
	isRepository, err := hasGitMarker(workingDirectory)
	if err != nil {
		return Result{}, err
	}
	if !isRepository {
		entries, loadErr := s.loadGlobal(ctx, resolved.Config)
		return Result{Snapshot: Snapshot{
			Config: resolved.Config, Projects: projects, Entries: entries,
			Workspaces: append([]models.Workspace(nil), resolved.Config.Workspaces...),
		}, Notes: publicNotes(resolved.Notes)}, loadErr
	}

	protectedNames := credentials.ProtectedNames(resolved.Config)
	g := git.NewForInventory(ctx, workingDirectory, protectedNames)
	repo, err := g.WorktreeRepository(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	listed, listErr := repo.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	worktrees := models.WorktreeModels(listed)
	if listErr != nil {
		inside, err := g.RunWithContext(ctx, "rev-parse", "--is-inside-work-tree")
		if err == nil && strings.TrimSpace(inside) == "false" {
			return Result{}, service.NewError(service.InventoryFailed,
				workingDirectory+" is inside a repository's Git folder; run the command in a worktree", false, nil, listErr)
		}
		return Result{}, listErr
	}
	info, infoErr := internalworktree.RepositoryInfoWithProjects(g, resolved.Config.Projects)
	if infoErr != nil {
		return Result{}, infoErr
	}
	entries := make([]Entry, 0, len(worktrees))
	for _, worktree := range worktrees {
		entries = append(entries, modelEntry(worktree, "", info))
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return Result{Snapshot: Snapshot{
		Config: resolved.Config, Projects: projects, Entries: entries,
		Workspaces: append([]models.Workspace(nil), resolved.Config.Workspaces...),
	}, Notes: publicNotes(resolved.Notes)}, nil
}

func hasGitMarker(path string) (bool, error) {
	current := filepath.Clean(path)
	for {
		_, err := os.Lstat(filepath.Join(current, ".git"))
		switch {
		case err == nil:
			return true, nil
		case !errors.Is(err, os.ErrNotExist):
			return false, fmt.Errorf("inspect repository marker: %w", err)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false, nil
		}
		current = parent
	}
}

func (s *currentSource) loadGlobal(ctx context.Context, cfg *models.Config) ([]Entry, error) {
	entries, err := discovery.DiscoverGlobalWorktreesContext(
		ctx,
		cfg.Worktree.BaseDir,
		cfg.Projects,
		credentials.ProtectedNames(cfg)...,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to discover worktrees: %w", err)
	}
	return publicEntries(entries), nil
}

func (s *currentSource) loadDashboard(
	ctx context.Context,
	request Request,
	cfg *models.Config,
) ([]Entry, []Entry, error) {
	protectedNames := credentials.ProtectedNames(cfg)
	entries, err := s.loadGlobal(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	paths := make([]string, len(cfg.Projects))
	for index, project := range cfg.Projects {
		paths[index] = project.Path
	}
	projectResults, err := scanRepositories(ctx, paths, func(
		ctx context.Context,
		path string,
	) ([]Entry, error) {
		entries, err := entriesForRepository(ctx, path, cfg.Projects, protectedNames)
		if err != nil && ctx.Err() == nil && !shared.IsIncompleteInventory(err) {
			if entry, ok := unreadableProjectEntry(ctx, path, cfg.Projects, err); ok {
				return []Entry{entry}, nil
			}
		}
		return entries, err
	})
	if err != nil {
		return nil, nil, err
	}
	for _, result := range projectResults {
		if result.err != nil {
			if shared.IsIncompleteInventory(result.err) {
				return nil, nil, result.err
			}
			continue
		}
		entries = mergeEntries(ctx, entries, result.entries)
	}
	var launchEntries []Entry
	launchDirectory := request.LaunchDirectory
	for _, entry := range entries {
		// Reading a folder inside it would wait for the same repository again.
		if launchDirectory != "" && entry.Unreadable && belongsToCheckout(ctx, launchDirectory, entry.Path) {
			launchEntries = []Entry{{Path: entry.Path, Unreadable: true, UnreadableReason: entry.UnreadableReason}}
			launchDirectory = ""
		}
	}
	if launchDirectory != "" {
		var loadErr error
		launchEntries, loadErr = entriesForRepository(
			ctx,
			launchDirectory,
			cfg.Projects,
			protectedNames,
		)
		if loadErr != nil {
			if ctx.Err() != nil {
				return nil, nil, loadErr
			}
			if shared.IsIncompleteInventory(loadErr) {
				return nil, nil, loadErr
			}
			// Without an entry, the dashboard would save the folder as a
			// workspace that is not a repository.
			if shared.IsBacklinkUnreadable(loadErr) {
				launchEntries = []Entry{{
					Path: launchDirectory, Unreadable: true,
					UnreadableReason: shared.BacklinkUnreadableReason(loadErr),
				}}
			}
		}
		entries = mergeEntries(ctx, entries, launchEntries)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return entries, launchEntries, nil
}

// belongsToCheckout reports whether directory lies in the checkout at root and
// not in another one nested there. A folder that cannot be read counts as part
// of root.
func belongsToCheckout(ctx context.Context, directory, root string) bool {
	if !utils.IsSameOrChildPathBounded(ctx, directory, root) {
		return false
	}
	rootKey := utils.PathKeyBounded(ctx, root)
	for current := utils.CanonicalPathBounded(ctx, directory); utils.PathKeyBounded(ctx, current) != rootKey; current = filepath.Dir(current) {
		if utils.IsPathStalled(current) {
			return true
		}
		gitDir, err := shared.ReadWorktreeBacklink(ctx, current)
		if shared.IsBacklinkUnreadable(err) {
			return true
		}
		if gitDir != "" || current == filepath.Dir(current) {
			return false
		}
	}
	return true
}

// unreadableProjectEntry keeps a registered repository that kwt cannot read in
// the dashboard. It returns false when no repository is left at path.
func unreadableProjectEntry(
	ctx context.Context,
	path string,
	projects []models.Project,
	scanErr error,
) (Entry, bool) {
	reason := ""
	if shared.IsBacklinkUnreadable(scanErr) {
		reason = shared.BacklinkUnreadableReason(scanErr)
	} else {
		reason = discovery.UnreadableRepositoryReason(ctx, path, scanErr)
	}
	if reason == "" {
		return Entry{}, false
	}
	var info *repositoryurl.RepositoryInfo
	for _, project := range projects {
		if project.Path != path {
			continue
		}
		if stored, ok := repositoryurl.CanonicalRepositoryInfo(project.Repository); ok {
			info = stored
		}
		break
	}
	if info == nil {
		info, _ = internalworktree.RepositoryInfoFromLexicalLocalPath(path)
	}
	return modelEntry(models.Worktree{
		Path: path, IsMain: true, Unreadable: true, UnreadableReason: reason,
	}, "", info), true
}

func scanRepositories(
	ctx context.Context,
	paths []string,
	scan func(context.Context, string) ([]Entry, error),
) ([]repositoryScanResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make([]repositoryScanResult, len(paths))
	jobs := make(chan int, len(paths))
	for index := range paths {
		jobs <- index
	}
	close(jobs)
	workerCount := min(len(paths), maxDashboardRepositoryScans)
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				if ctx.Err() != nil {
					return
				}
				results[index].entries, results[index].err = scan(ctx, paths[index])
			}
		}()
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		for _, result := range results {
			if _, ok := errors.AsType[*shared.LockWaitError](result.err); ok {
				return nil, result.err
			}
		}
		return nil, err
	}
	return results, nil
}

func entriesForRepository(
	ctx context.Context,
	path string,
	projects []models.Project,
	protectedNames []string,
) (entries []Entry, err error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	err = discovery.ReadRepository(ctx, path, func(ctx context.Context) error {
		repo, err := git.NewForInventory(ctx, path, protectedNames).WorktreeRepository(ctx, nil)
		if err != nil {
			return err
		}
		listed, identities, err := discovery.ListRepository(ctx, repo, []string{path}, projects, protectedNames)
		if err != nil {
			return err
		}
		identity := identities[0]
		if identity.RepositoryInfo == nil {
			return fmt.Errorf("resolve repository identity of %s", path)
		}
		entries = make([]Entry, 0, len(listed))
		for _, worktree := range models.WorktreeModels(listed) {
			entries = append(entries, modelEntry(worktree, identity.RepositoryURL, identity.RepositoryInfo))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

func publicEntries(entries []*discovery.GlobalWorktreeEntry) []Entry {
	result := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		public := Entry{
			Path: entry.Path, Branch: entry.Branch, CommitHash: entry.CommitHash,
			IsMain: entry.IsMain, CreatedAt: entry.CreatedAt, Generation: entry.Generation,
			Unreadable: entry.Unreadable, UnreadableReason: entry.UnreadableReason,
			Repository: Repository{URL: entry.RepositoryURL},
		}
		if entry.RepositoryInfo != nil {
			public.Repository.Host = entry.RepositoryInfo.Host
			public.Repository.Owner = entry.RepositoryInfo.Owner
			public.Repository.Name = entry.RepositoryInfo.Repository
			public.Repository.FullPath = entry.RepositoryInfo.FullPath
			public.SessionName = tmux.WorkspaceSessionName(entry.RepositoryInfo, entry.Branch, entry.Path)
		}
		result = append(result, public)
	}
	return result
}

func modelEntry(worktree models.Worktree, repositoryURL string, info *repositoryurl.RepositoryInfo) Entry {
	entry := Entry{
		Path: worktree.Path, Branch: worktree.Branch, CommitHash: worktree.CommitHash,
		IsMain: worktree.IsMain, CreatedAt: worktree.CreatedAt, Generation: worktree.Generation,
		Unreadable: worktree.Unreadable, UnreadableReason: worktree.UnreadableReason,
		Repository: Repository{URL: repositoryURL},
	}
	if info != nil {
		entry.Repository.Host = info.Host
		entry.Repository.Owner = info.Owner
		entry.Repository.Name = info.Repository
		entry.Repository.FullPath = info.FullPath
		entry.SessionName = tmux.WorkspaceSessionName(info, entry.Branch, entry.Path)
	}
	return entry
}

func publishedProjectRegistrations(
	ctx context.Context,
	trustStorePath string,
	registrations []config.ProjectRegistration,
	protectedNames ...string,
) ([]InventoryProject, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(registrations) == 0 {
		return []InventoryProject{}, nil
	}
	type inspectedProject struct {
		project InventoryProject
		ok      bool
		err     error
	}
	inspected := make([]inspectedProject, len(registrations))
	jobs := make(chan int, len(registrations))
	for index := range registrations {
		jobs <- index
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(len(registrations), maxDashboardRepositoryScans) {
		workers.Go(func() {
			for index := range jobs {
				if ctx.Err() != nil {
					return
				}
				registration := registrations[index]
				if registration.Persisted.Path == "" || registration.Effective.Path == "" {
					continue
				}
				identity, err := publishedProjectIdentity(ctx, registration, protectedNames...)
				if err != nil {
					continue
				}
				fingerprint, err := registration.Fingerprint()
				if err != nil {
					inspected[index].err = err
					return
				}
				pathIssue := ProjectPathIssueContext(ctx, registration.Effective.Path)
				configTrust := config.ConfigTrustNone
				if pathIssue == "" {
					configTrust = config.TargetConfigTrustContext(
						ctx, trustStorePath, registration.Effective.Path,
					)
				}
				inspected[index] = inspectedProject{
					project: InventoryProject{
						Repository:              identity,
						Name:                    registration.Persisted.Name,
						Path:                    registration.Persisted.Path,
						LastTouched:             registration.Persisted.LastTouched,
						RegistrationFingerprint: fingerprint,
						PathIssue:               pathIssue,
						ConfigTrust:             string(configTrust),
					},
					ok: true,
				}
			}
		})
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make([]InventoryProject, 0, len(registrations))
	for _, item := range inspected {
		if item.err != nil {
			return nil, item.err
		}
		if item.ok {
			result = append(result, item.project)
		}
	}
	return result, nil
}

// withoutLogins copies the configuration that the inventory publishes and saves.
// Older kwt versions stored the login of a project's address. Registration checks
// compare the stored address, so they read the configuration itself.
func withoutLogins(cfg *models.Config) *models.Config {
	if cfg == nil {
		return nil
	}
	published := *cfg
	published.Projects = slices.Clone(cfg.Projects)
	for i := range published.Projects {
		published.Projects[i].Repository = repositoryurl.WithoutLogin(published.Projects[i].Repository)
	}
	return &published
}

// ProjectPathIssue distinguishes an absent checkout from an inaccessible path
// without discarding the registration or running Git during registry listing.
func ProjectPathIssue(path string) string {
	return ProjectPathIssueContext(context.Background(), path)
}

// ProjectPathIssueContext is ProjectPathIssue with a bounded filesystem probe
// so a hung network mount reports "unavailable" instead of stalling listing.
func ProjectPathIssueContext(ctx context.Context, path string) string {
	info, err := utils.StatBounded(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		return "missing"
	}
	if err != nil || !info.IsDir() {
		return "unavailable"
	}
	return ""
}

func mergeEntries(ctx context.Context, existing, incoming []Entry) []Entry {
	result := append([]Entry(nil), existing...)
	seen := make(map[string]struct{}, len(result))
	for _, entry := range result {
		seen[utils.PathKeyBounded(ctx, entry.Path)] = struct{}{}
	}
	for _, entry := range incoming {
		key := utils.PathKeyBounded(ctx, entry.Path)
		if _, ok := seen[key]; ok {
			continue
		}
		result = append(result, entry)
		seen[key] = struct{}{}
	}
	return result
}

func publicNotes(notes []config.ConfigNote) []Note {
	result := make([]Note, len(notes))
	for index, note := range notes {
		result[index] = Note{Code: note.Code, Path: note.Path}
	}
	return result
}

func (s *currentSource) annotateProtectedSockets(
	ctx context.Context,
	includeSocketName bool,
	entryGroups ...[]Entry,
) error {
	records, err := s.importRecords(ctx)
	if err != nil {
		return err
	}
	for _, entries := range entryGroups {
		annotateProtectedEntries(ctx, records, entries, includeSocketName)
	}
	return nil
}

// protectMovedImports runs after Core reported its terminals.
func (s *currentSource) protectMovedImports(ctx context.Context, entryGroups ...[]Entry) error {
	records, err := s.importRecords(ctx)
	if err != nil {
		return err
	}
	for _, entries := range entryGroups {
		for index := range entries {
			protectMovedImport(ctx, records, &entries[index])
		}
	}
	return nil
}

func (s *currentSource) importRecords(ctx context.Context) (map[string]pullrequest.Provenance, error) {
	records := make(map[string]pullrequest.Provenance)
	err := pullrequest.NewFileStore(filepath.Join(s.home, "pull-requests.json")).View(
		ctx,
		func(current map[string]pullrequest.Provenance) error {
			for key, record := range current {
				records[key] = record
			}
			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to read pull-request provenance: %w", err)
	}
	return records, nil
}

// protectMovedImport marks an entry whose generation belongs to an import that
// is recorded only at another path, because it was moved or copied. A session
// found by that generation belongs to the recorded checkout.
func protectMovedImport(ctx context.Context, records map[string]pullrequest.Provenance, entry *Entry) {
	moved := false
	for _, record := range records {
		if entry.Generation == "" || record.Workspace.Generation != entry.Generation {
			continue
		}
		if utils.PathKeyBounded(ctx, record.Workspace.Path) == utils.PathKeyBounded(ctx, entry.Path) {
			return
		}
		moved = true
	}
	if moved {
		entry.TmuxSocketName, entry.TmuxAttachMode, entry.SessionLive = "", models.TmuxAttachProtected, false
		entry.WorkspaceAddress, entry.WorkspaceCreatedMS = "", 0
	}
}

func annotateProtectedEntries(
	ctx context.Context,
	records map[string]pullrequest.Provenance,
	entries []Entry,
	includeSocketName bool,
) {
	for index := range entries {
		for _, record := range records {
			workspace := record.Workspace
			repository := workspace.Repository
			if repository == "" {
				repository = record.Project.Identity
			}
			if utils.PathKeyBounded(ctx, workspace.Path) != utils.PathKeyBounded(ctx, entries[index].Path) ||
				(workspace.Generation == "" && workspace.Branch != entries[index].Branch) ||
				(!pullrequest.EqualRepositoryIdentity(repository, entries[index].Repository.FullPath) &&
					(!pullrequest.ProvenanceHasRepositoryIdentity(record, repository) ||
						!pullrequest.ProvenanceHasRepositoryIdentity(
							record,
							entries[index].Repository.FullPath,
						))) {
				continue
			}
			if workspace.Generation != "" && workspace.Generation != entries[index].Generation {
				continue
			}
			entries[index].TmuxSocketName = ""
			entries[index].TmuxAttachMode = models.TmuxAttachProtected
			// Shared-server liveness was observed for a different endpoint. Protected
			// liveness is not part of inventory's provenance-only annotation.
			entries[index].SessionLive = false
			if !pullrequest.ProvenanceComplete(record) {
				break
			}
			verifiedSession := false
			for _, identity := range pullrequest.ProvenanceRepositoryIdentities(record) {
				info, ok := repositoryurl.CanonicalRepositoryInfo(identity)
				if ok && tmux.MatchesWorkspaceSessionName(
					workspace.SessionName,
					info,
					workspace.Branch,
					workspace.Path,
				) {
					verifiedSession = true
					break
				}
			}
			if verifiedSession {
				entries[index].SessionName = workspace.SessionName
				if includeSocketName {
					entries[index].TmuxSocketName = tmux.ProtectedWorkspaceSocketName(
						workspace.SessionName,
						workspace.Path,
					)
				}
			}
			break
		}
		protectMovedImport(ctx, records, &entries[index])
	}
}
