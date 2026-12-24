package pullrequest

import (
	"context"
	"fmt"

	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// LinkWorkspaceBackend verifies source tracking and supplies the same locked
// inventory for conflict checks.
type LinkWorkspaceBackend interface {
	WithLinkWorkspace(context.Context, string, PullRequest, func(Workspace, []Workspace) error) error
}

// WithLinkStore keeps ordinary associations separate from protected import
// provenance. Consumers of the import store must never treat a link as trust
// or permission to change a workspace's session policy.
func (s *Service) WithLinkStore(store Store) *Service {
	s.links = store
	return s
}

// Link associates a PR with a verified existing checkout without changing Git
// refs, push configuration, files, or terminal sessions. Wait for the repository
// before taking either machine-wide record lock.
func (s *Service) Link(ctx context.Context, project Project, selector, path string) (result ImportResult, err error) {
	repository, err := RepositoryFromProject(project)
	if err != nil {
		return result, err
	}
	project.Identity = repository.Identity
	pr, err := s.resolvePullRequest(ctx, repository, selector)
	if err != nil {
		return result, err
	}
	backend, ok := s.backend.(LinkWorkspaceBackend)
	if !ok || s.links == nil {
		return result, NewError(CodeWorkspaceCreation, "workspace linking is unavailable", false, nil)
	}
	err = backend.WithLinkWorkspace(ctx, path, pr, func(ws Workspace, inventory []Workspace) error {
		paths := workspacePaths(inventory)
		return s.store.View(ctx, func(imports map[string]Provenance) error {
			return s.links.Update(ctx, func(records map[string]Provenance) error {
				var linkErr error
				result, linkErr = s.recordLink(project, pr, ws, paths, imports, records)
				return linkErr
			})
		})
	})
	if err != nil {
		return ImportResult{}, AsError(err, CodeWorkspaceCreation, "failed to link pull request")
	}
	return result, nil
}

func (s *Service) recordLink(
	project Project, pr PullRequest, ws Workspace, paths map[string]Workspace,
	imports, records map[string]Provenance,
) (ImportResult, error) {
	var result ImportResult
	if _, record, found := s.findProvenance(imports, paths, project, pr); found {
		if !s.sameProjectClone(record, project) {
			return result, NewError(CodeConflict, "pull request is recorded for a different project clone", false, nil)
		}
		for path, live := range paths {
			if protectedImportMatches(record.Workspace, path, live.Generation) {
				return result, NewError(CodeConflict, "pull request already has a protected import", false, nil)
			}
		}
	}
	path := utils.CanonicalPath(ws.Path)
	for _, record := range imports {
		if protectedImportMatches(record.Workspace, path, ws.Generation) {
			return result, NewError(CodeConflict, "workspace already has protected import provenance", false, nil)
		}
	}
	if ws.Generation == "" {
		return result, NewError(CodeConflict, "workspace has no durable generation", false, nil)
	}
	alreadyLinked := false
	if key, record, found := s.findProvenance(records, paths, project, pr); found {
		if !s.sameProjectClone(record, project) {
			return result, NewError(CodeConflict, "pull request is linked in a different project clone", false, nil)
		}
		if live, exists := matchingLinkedWorkspace(paths, record); exists && utils.CanonicalPath(live.Path) != path {
			return result, NewError(CodeConflict, "pull request is already linked to another worktree", false, nil)
		}
		alreadyLinked = record.Workspace.Generation == ws.Generation &&
			utils.CanonicalPath(record.Workspace.Path) == path &&
			record.Workspace.Branch == ws.Branch && s.provenanceSourceMatches(record, pr)
		delete(records, key)
	}
	for otherKey, record := range records {
		if record.Workspace.Generation != ws.Generation {
			continue
		}
		record = followMovedWorkspace(paths, project, record)
		if utils.CanonicalPath(record.Workspace.Path) == path {
			if record.Workspace.Branch == ws.Branch {
				return result, NewError(CodeConflict, "workspace is already linked to another pull request", false, nil)
			}
			delete(records, otherKey)
		}
	}
	records[pr.ID] = s.newProvenance(pr, project, ws)
	result = linkedResult(pr, project, ws)
	if !alreadyLinked {
		result.Status = LinkCreated
	}
	return result, nil
}

// Match kwt open's protection check: a generation survives git worktree move.
// Only legacy imports without a generation rely on the recorded path.
func protectedImportMatches(recorded Workspace, canonicalPath, generation string) bool {
	if recorded.Generation != "" {
		return recorded.Generation == generation
	}
	return utils.CanonicalPath(recorded.Path) == canonicalPath
}

func workspacePaths(workspaces []Workspace) map[string]Workspace {
	paths := make(map[string]Workspace, len(workspaces))
	for _, ws := range workspaces {
		paths[utils.CanonicalPath(ws.Path)] = ws
	}
	return paths
}

func matchingLinkedWorkspace(paths map[string]Workspace, record Provenance) (Workspace, bool) {
	ws, ok := paths[utils.CanonicalPath(record.Workspace.Path)]
	// PR discovery does not resolve ordinary runtime endpoints. Callers open
	// these workspaces through the normal workspace command, never PR attach.
	ws.TmuxAttachMode = models.TmuxAttachNone
	return ws, ok && ws.State != workspaceMissing && record.Workspace.Generation != "" &&
		ws.Generation == record.Workspace.Generation && ws.Branch == record.Workspace.Branch
}

func linkedResult(pr PullRequest, project Project, ws Workspace) ImportResult {
	ws.TmuxAttachMode = models.TmuxAttachNone
	result := ImportResult{Status: ImportLinked, PullRequest: pr, Project: project, Workspace: ws}
	result.PullRequest.Linked = true
	result.PullRequest.Workspace = &result.Workspace
	return result
}

func (s *Service) loadLinks(ctx context.Context) (map[string]Provenance, error) {
	if s.links == nil {
		return nil, nil
	}
	records := make(map[string]Provenance)
	if err := s.links.View(ctx, func(current map[string]Provenance) error {
		for key, record := range current {
			records[key] = record
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read pull-request links: %w", err)
	}
	return records, nil
}

func (s *Service) linkedWorkspaceFromRecords(records map[string]Provenance, project Project, pr PullRequest, paths map[string]Workspace) (Workspace, bool) {
	if len(records) == 0 {
		return Workspace{}, false
	}
	_, record, ok := s.findProvenance(records, paths, project, pr)
	if ok && s.sameProjectClone(record, project) && s.provenanceSourceMatches(record, pr) {
		return matchingLinkedWorkspace(paths, record)
	}
	return Workspace{}, false
}

func (s *Service) linkedWorkspace(ctx context.Context, project Project, pr PullRequest, paths map[string]Workspace) (Workspace, bool, error) {
	records, err := s.loadLinks(ctx)
	if err != nil {
		return Workspace{}, false, err
	}
	ws, found := s.linkedWorkspaceFromRecords(records, project, pr, paths)
	return ws, found, nil
}
