package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kwt/internal/template"
	"go.kenn.io/kwt/internal/tmux"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

type Provider interface {
	List(context.Context, Repository, string) ([]PullRequest, error)
	Get(context.Context, Repository, int) (PullRequest, error)
}

type WorkspaceBackend interface {
	ListWorkspaces(context.Context) ([]Workspace, error)
	// PlanWorkspace returns the workspace an import of branch would create,
	// including its generation, without creating it.
	PlanWorkspace(branch string) (Workspace, error)
	ImportPullRequest(context.Context, PullRequest, Workspace) (Workspace, error)
	Rollback(context.Context, Workspace) error
	// RemainingImport returns the workspace of an import that did not finish,
	// without the path and branch that certainly do not exist any more.
	RemainingImport(context.Context, Workspace) (Workspace, error)
}

type WorkspaceCreationCoordinator interface {
	AcquireWorkspaceCreation(context.Context, string) (func() error, error)
}

type Store interface {
	View(context.Context, func(map[string]Provenance) error) error
	Update(context.Context, func(map[string]Provenance) error) error
}

type Service struct {
	provider          Provider
	backend           WorkspaceBackend
	store             Store
	projectIdentities []string
}

func NewService(
	provider Provider,
	backend WorkspaceBackend,
	store Store,
	projectIdentities ...string,
) *Service {
	service := &Service{provider: provider, backend: backend, store: store}
	for _, identity := range projectIdentities {
		repository, err := RepositoryFromProject(Project{Identity: identity})
		if err != nil || service.hasProjectIdentity(repository.Identity) {
			continue
		}
		service.projectIdentities = append(
			service.projectIdentities,
			repository.Identity,
		)
	}
	return service
}

func (s *Service) List(ctx context.Context, project Project, state string) ([]PullRequest, error) {
	repository, err := RepositoryFromProject(project)
	if err != nil {
		return nil, err
	}
	project.Identity = repository.Identity
	prs, err := s.provider.List(ctx, repository, state)
	if err != nil {
		return nil, err
	}
	workspaces, err := s.backend.ListWorkspaces(ctx)
	if err != nil {
		return nil, NewError(CodeWorkspaceCreation, "failed to inspect project workspaces", false, err)
	}
	paths := make(map[string]Workspace, len(workspaces))
	for _, workspace := range workspaces {
		paths[utils.CanonicalPath(workspace.Path)] = workspace
	}
	records := make(map[string]Provenance)
	if err := s.store.View(ctx, func(current map[string]Provenance) error {
		for key, record := range current {
			records[key] = record
		}
		return nil
	}); err != nil {
		return nil, NewError(CodeWorkspaceCreation, "failed to read pull-request provenance", false, err)
	}
	for i := range prs {
		prs[i].Source.IsFork = !EqualRepositoryIdentity(prs[i].Source.Repository.Identity, prs[i].Repository.Identity)
		_, record, ok := s.findProvenance(records, paths, project, prs[i])
		if ok && s.sameProjectClone(record, project) &&
			s.provenanceSourceMatches(record, prs[i]) {
			if workspace, live := matchingProvenanceWorkspace(paths, record); live {
				prs[i].Imported = true
				prs[i].Workspace = &workspace
			}
		}
	}
	return prs, nil
}

func (s *Service) Import(ctx context.Context, project Project, selector string) (result ImportResult, err error) {
	repository, err := RepositoryFromProject(project)
	if err != nil {
		return result, err
	}
	project.Identity = repository.Identity
	number, err := ParseSelector(selector, repository.Identity)
	if err != nil {
		return result, err
	}
	pr, err := s.provider.Get(ctx, repository, number)
	if err != nil {
		return result, err
	}
	if !EqualRepositoryIdentity(pr.Repository.Identity, repository.Identity) {
		return result, NewError(CodeRepositoryMismatch,
			fmt.Sprintf("pull request belongs to %s, not project %s", pr.Repository.Identity, repository.Identity),
			false, nil)
	}
	if strings.TrimSpace(pr.Source.Repository.Identity) == "" || strings.TrimSpace(pr.Source.Name) == "" {
		return result, NewError(CodeInaccessibleHead, "pull-request head repository or branch is unavailable", false, nil)
	}
	pr.Source.IsFork = !EqualRepositoryIdentity(pr.Source.Repository.Identity, pr.Repository.Identity)
	branch, err := s.importBranch(ctx, project, pr)
	if err != nil {
		return result, err
	}
	if coordinator, ok := s.backend.(WorkspaceCreationCoordinator); ok {
		release, acquireErr := coordinator.AcquireWorkspaceCreation(ctx, branch)
		if acquireErr != nil {
			return result, AsError(
				acquireErr,
				CodeWorkspaceCreation,
				"failed to coordinate pull-request workspace creation",
			)
		}
		defer func() {
			if releaseErr := release(); releaseErr != nil {
				err = errors.Join(
					err,
					NewError(
						CodeWorkspaceCreation,
						"failed to release pull-request workspace creation lock",
						false,
						releaseErr,
					),
				)
			}
		}()
	}
	// Every command that reads import records waits for the record lock, so it
	// is held only to reserve the import and to record it, never while waiting
	// for the repository lock or fetching. The caller's project claim keeps
	// another import of this project from starting in between.
	workspaces, err := s.backend.ListWorkspaces(ctx)
	if err != nil {
		return result, NewError(CodeWorkspaceCreation, "failed to inspect project workspaces", false, err)
	}
	byPath := make(map[string]Workspace, len(workspaces))
	for _, workspace := range workspaces {
		byPath[utils.CanonicalPath(workspace.Path)] = workspace
	}
	var reservation importReservation
	err = s.store.Update(ctx, func(records map[string]Provenance) error {
		if currentBranch := s.importBranchFromState(
			records,
			byPath,
			project,
			pr,
		); currentBranch != branch {
			return NewError(
				CodeConflict,
				"pull-request import state changed; retry the import",
				true,
				nil,
			)
		}
		recordKey, record, ok := s.findProvenance(records, byPath, project, pr)
		if ok {
			sameClone := s.sameProjectClone(record, project)
			if !sameClone && !ProjectMissing(record.Project.Path) {
				return NewError(
					CodeConflict,
					"pull request is recorded for a different project clone",
					false, nil,
				)
			}
			if workspace, live := matchingProvenanceWorkspace(byPath, record); live && sameClone {
				if !ProvenanceComplete(record) {
					return UnfinishedImportError(workspace.Path)
				}
				if !s.provenanceSourceMatches(record, pr) {
					return NewError(CodeConflict,
						"pull-request source repository or branch changed after import", false, nil)
				}
				if _, taken := records[pr.ID]; !taken {
					delete(records, recordKey)
					recordKey = pr.ID
				}
				aliases := s.mergedRepositoryAliases(record)
				record.PullRequestID = pr.ID
				record.Provider = pr.Provider
				record.Repository = pr.Repository.Identity
				record.RepositoryAliases = aliases
				record.Number = pr.Number
				record.URL = pr.URL
				record.SourceRepo = NormalizeRepositoryIdentity(pr.Source.Repository.Identity)
				record.SourceBranch = pr.Source.Name
				record.Project.Identity = project.Identity
				persistedWorkspace := workspace
				if record.Workspace.Branch != "" && workspace.Branch != record.Workspace.Branch {
					persistedWorkspace.Branch = record.Workspace.Branch
					if record.Workspace.ID != "" &&
						EqualRepositoryIdentity(record.Workspace.Repository, project.Identity) {
						persistedWorkspace.ID = record.Workspace.ID
					} else {
						persistedWorkspace.ID = project.Identity + ":" + record.Workspace.Branch + ":" + template.ShortHash(persistedWorkspace.Path)
					}
				}
				if persistedWorkspace.TmuxSocketName == "" && record.Workspace.SessionName != "" {
					persistedWorkspace.SessionName = record.Workspace.SessionName
				}
				record.Workspace = persistedWorkspace
				records[recordKey] = record
				result = ImportResult{Status: ImportExisting, PullRequest: pr, Project: project, Workspace: workspace}
				result.PullRequest.Imported = true
				result.PullRequest.Workspace = &result.Workspace
				return nil
			}
			// A checkout that may come back keeps its record, which is what
			// protects it from being opened as an ordinary worktree.
			if sameClone && !workspaceRegistered(byPath, record) {
				delete(records, recordKey)
				reservation.replacedKey, reservation.replaced = recordKey, &record
			}
		}

		planned, planErr := s.backend.PlanWorkspace(branch)
		if planErr != nil {
			return planErr
		}
		planned = protectedWorkspaceEndpoint(
			planned,
			[]string{pr.Repository.Identity, project.Identity},
		)
		reservation.record = s.newProvenance(pr, project, planned)
		reservation.record.SourceRepo, reservation.record.SourceBranch = "", ""
		reservation.key = pr.ID
		if _, taken := records[pr.ID]; taken {
			reservation.key += "@" + planned.Generation
		}
		records[reservation.key] = reservation.record
		return nil
	})
	if err != nil {
		return ImportResult{}, AsError(err, CodeWorkspaceCreation, "pull-request import failed")
	}
	if result.Status == ImportExisting {
		return result, nil
	}
	workspace, leftover, err := s.createReserved(ctx, pr, project, reservation)
	if err != nil {
		if leftover {
			// Contributor files may remain; their record keeps them protected.
			return ImportResult{}, err
		}
		if releaseErr := s.releaseReservation(ctx, reservation); releaseErr != nil {
			err = errors.Join(err, NewError(
				CodeWorkspaceCreation, "failed to release pull-request import record", false, releaseErr))
		}
		return ImportResult{}, err
	}
	result = ImportResult{Status: ImportCreated, PullRequest: pr, Project: project, Workspace: workspace}
	result.PullRequest.Imported = true
	result.PullRequest.Workspace = &result.Workspace
	return result, nil
}

// importReservation is the record that marks a planned workspace as a
// pull-request import before its contributor files exist, and the stale record
// it replaced.
type importReservation struct {
	key         string
	record      Provenance
	replacedKey string
	replaced    *Provenance
}

// createReserved creates and records the reserved workspace. On failure it
// removes what it created, as far as ownership can be proven, and reports
// whether anything may be left over.
func (s *Service) createReserved(
	ctx context.Context,
	pr PullRequest,
	project Project,
	reservation importReservation,
) (created Workspace, leftover bool, err error) {
	workspace, err := s.backend.ImportPullRequest(ctx, pr, reservation.record.Workspace)
	if err != nil {
		typed := AsError(err, CodeWorkspaceCreation, "failed to create pull-request workspace")
		if workspace.Path == "" && workspace.Branch == "" {
			return Workspace{}, false, typed
		}
		if workspace.preserveOnImportError {
			return Workspace{}, true, NewError(
				CodeWorkspaceCreation,
				"pull-request import failed; "+leftoverMessage(workspace),
				false, err,
			)
		}
		leftover, err := s.rollBack(ctx, workspace, typed, "workspace setup failed")
		return Workspace{}, leftover, err
	}
	workspace = protectedWorkspaceEndpoint(
		workspace,
		[]string{pr.Repository.Identity, project.Identity},
	)
	err = s.store.Update(ctx, func(records map[string]Provenance) error {
		if records[reservation.key].Workspace.Generation != reservation.record.Workspace.Generation {
			return NewError(
				CodeConflict,
				"pull-request import record changed; retry the import",
				true,
				nil,
			)
		}
		records[reservation.key] = s.newProvenance(pr, project, workspace)
		return nil
	})
	if err != nil {
		leftover, err := s.rollBack(
			ctx, workspace, err, "workspace created but provenance could not be persisted",
		)
		return Workspace{}, leftover, err
	}
	return workspace, false, nil
}

// rollBack removes a created workspace. It returns the import's error and
// whether the workspace is left over because cleanup failed.
func (s *Service) rollBack(
	ctx context.Context, created Workspace, cause error, reason string,
) (leftover bool, err error) {
	// Cleanup must finish after cancellation. The project claim and registry
	// lease still apply; the record lock is not held.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if rollbackErr := s.backend.Rollback(cleanupCtx, created); rollbackErr != nil {
		checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelCheck()
		remaining, checkErr := s.backend.RemainingImport(checkCtx, created)
		if remaining.Path != "" || remaining.Branch != "" {
			return true, NewError(CodeWorkspaceCreation,
				reason+" and rollback failed; "+leftoverMessage(remaining),
				false, errors.Join(cause, rollbackErr, checkErr))
		}
	}
	var typed *Error
	if errors.As(cause, &typed) {
		return false, NewError(
			typed.Code,
			typed.Message+"; "+reason+"; rolled it back",
			typed.Retryable,
			cause,
		)
	}
	return false, NewError(CodeWorkspaceCreation, reason+"; rolled it back", false, cause)
}

// leftoverMessage names what a failed import left behind.
func leftoverMessage(remaining Workspace) string {
	var parts []string
	switch {
	case remaining.Path == "":
	case remaining.State == workspaceMissing:
		parts = append(parts, fmt.Sprintf("the Git registration of %q, if the import created it,", remaining.Path))
	default:
		parts = append(parts, fmt.Sprintf("path %q", remaining.Path))
	}
	if remaining.Branch != "" {
		parts = append(parts, fmt.Sprintf("branch %q", remaining.Branch))
	}
	names := strings.Join(parts, " and ")
	if remaining.leftoverUnchecked {
		return "kwt could not check whether it left " + names + " behind; manual cleanup may be required"
	}
	return "it left " + names + " behind; manual cleanup is required"
}

// releaseReservation withdraws a failed import's reservation and restores the
// stale record it replaced, whose branch the next import must still avoid.
func (s *Service) releaseReservation(ctx context.Context, reservation importReservation) error {
	// An interrupted import must not leave its reservation behind.
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.store.Update(releaseCtx, func(records map[string]Provenance) error {
		if records[reservation.key].Workspace.Generation != reservation.record.Workspace.Generation {
			return nil
		}
		delete(records, reservation.key)
		if reservation.replaced != nil {
			records[reservation.replacedKey] = *reservation.replaced
		}
		return nil
	})
}

func (s *Service) newProvenance(pr PullRequest, project Project, workspace Workspace) Provenance {
	return Provenance{
		PullRequestID: pr.ID, Provider: pr.Provider, Repository: pr.Repository.Identity,
		RepositoryAliases: s.mergedRepositoryAliases(Provenance{
			Repository: pr.Repository.Identity,
		}),
		Number: pr.Number, URL: pr.URL, HeadSHA: pr.HeadSHA,
		SourceRepo: pr.Source.Repository.Identity, SourceBranch: pr.Source.Name,
		Project: project, Workspace: workspace,
	}
}

func (s *Service) importBranch(
	ctx context.Context,
	project Project,
	pr PullRequest,
) (string, error) {
	records := make(map[string]Provenance)
	if err := s.store.View(ctx, func(current map[string]Provenance) error {
		for key, record := range current {
			records[key] = record
		}
		return nil
	}); err != nil {
		return "", NewError(
			CodeWorkspaceCreation,
			"failed to read pull-request provenance",
			false,
			err,
		)
	}
	// Read provenance first so a finished import cannot pair its new record
	// with an older workspace snapshot and look removed.
	workspaces, err := s.backend.ListWorkspaces(ctx)
	if err != nil {
		return "", NewError(
			CodeWorkspaceCreation,
			"failed to inspect project workspaces",
			false,
			err,
		)
	}
	byPath := make(map[string]Workspace, len(workspaces))
	for _, workspace := range workspaces {
		byPath[utils.CanonicalPath(workspace.Path)] = workspace
	}
	s.forgetVanishedImports(ctx, records, byPath, project, pr)
	return s.importBranchFromState(records, byPath, project, pr), nil
}

// forgetVanishedImports withdraws the records of imports of pr that did not
// finish and left nothing behind, so that the next import can use the ordinary
// branch name. A record stays while that name is taken, because the next import
// must then choose another one, and when anything cannot be checked. A record
// without a generation also stays, because its checkout may have moved unnoticed.
// The caller's project claim keeps out an import that is still running.
func (s *Service) forgetVanishedImports(
	ctx context.Context,
	records map[string]Provenance,
	byPath map[string]Workspace,
	project Project,
	pr PullRequest,
) {
	vanished := func(workspace Workspace) bool {
		remaining, err := s.backend.RemainingImport(ctx, workspace)
		return err == nil && remaining.Path == "" && remaining.Branch == ""
	}
	for _, key := range s.provenanceKeys(records, pr) {
		record := records[key]
		if ProvenanceComplete(record) || record.Workspace.Generation == "" || !s.sameProjectClone(record, project) ||
			workspaceRegistered(byPath, record) || !vanished(record.Workspace) {
			continue
		}
		ordinary, err := s.backend.PlanWorkspace(importBranchName(pr))
		if err != nil || !vanished(ordinary) {
			return
		}
		err = s.store.Update(ctx, func(current map[string]Provenance) error {
			if !reflect.DeepEqual(current[key], record) {
				return errors.New("pull-request import record changed")
			}
			delete(current, key)
			return nil
		})
		if err == nil {
			delete(records, key)
		}
	}
}

func (s *Service) importBranchFromState(
	records map[string]Provenance,
	byPath map[string]Workspace,
	project Project,
	pr PullRequest,
) string {
	_, record, ok := s.findProvenance(records, byPath, project, pr)
	if !ok {
		return importBranchName(pr)
	}
	if _, live := matchingProvenanceWorkspace(byPath, record); live && s.sameProjectClone(record, project) {
		return record.Workspace.Branch
	}
	return reassociationBranchName(pr, records, s.provenanceKeys(records, pr))
}

// reassociationBranchName avoids the branches of all earlier imports of pr,
// which can outlive their checkouts and move along with the repository.
func reassociationBranchName(pr PullRequest, records map[string]Provenance, keys []string) string {
	var association []string
	for _, key := range keys {
		workspace := records[key].Workspace
		association = append(association,
			workspace.ID,
			workspace.Branch,
			utils.CanonicalPath(workspace.Path),
			workspace.Generation,
		)
	}
	return importBranchName(pr) + "-" + template.ShortHash(strings.Join(association, "\x00"))
}

// provenanceKeys returns the keys of all records of pr in a fixed order. There
// is more than one when an earlier import's checkout may still come back.
func (s *Service) provenanceKeys(records map[string]Provenance, pr PullRequest) []string {
	var keys []string
	for key, record := range records {
		if key != pr.ID && (record.Number != pr.Number ||
			!s.recordRepositoryMatches(record, pr.Repository.Identity) ||
			record.Provider != "" && !strings.EqualFold(record.Provider, pr.Provider)) {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// findProvenance returns the record of pr that matters most to project, at its
// checkout's current paths: a live checkout, then a record of this clone, then
// one of another clone that still exists, then one whose clone is missing.
func (s *Service) findProvenance(
	records map[string]Provenance,
	byPath map[string]Workspace,
	project Project,
	pr PullRequest,
) (foundKey string, found Provenance, ok bool) {
	best := -1
	for _, key := range s.provenanceKeys(records, pr) {
		record := followMovedWorkspace(byPath, project, records[key])
		rank := 0
		if s.sameProjectClone(record, project) {
			rank = 2
			if _, live := matchingProvenanceWorkspace(byPath, record); live {
				rank = 3
			}
		} else if !ProjectMissing(record.Project.Path) {
			rank = 1
		}
		if rank > best {
			best, foundKey, found = rank, key, record
		}
	}
	return foundKey, found, best >= 0
}

// followMovedWorkspace returns record at the paths where project now has its
// checkout. The generation identifies the checkout; paths can be reused.
func followMovedWorkspace(byPath map[string]Workspace, project Project, record Provenance) Provenance {
	if record.Workspace.Generation == "" {
		return record
	}
	for _, workspace := range byPath {
		if workspace.State == workspaceMissing || workspace.Generation != record.Workspace.Generation {
			continue
		}
		if moved, ok := record.MovedTo(project.Path, workspace.Path); ok {
			return moved
		}
	}
	return record
}

// workspaceRegistered reports whether Git still registers the recorded checkout.
// An older record without a generation has only its path to go by.
func workspaceRegistered(byPath map[string]Workspace, record Provenance) bool {
	if record.Workspace.Generation == "" {
		return byPath[utils.CanonicalPath(record.Workspace.Path)].State == workspaceMissing
	}
	for _, workspace := range byPath {
		if workspace.Generation == record.Workspace.Generation {
			return true
		}
	}
	return false
}

func (s *Service) sameProjectClone(record Provenance, current Project) bool {
	if utils.CanonicalPath(record.Project.Path) !=
		utils.CanonicalPath(current.Path) {
		return false
	}
	if EqualRepositoryIdentity(record.Project.Identity, current.Identity) {
		return true
	}
	return ProvenanceHasRepositoryIdentity(
		record,
		record.Project.Identity,
	) && s.hasProjectIdentity(
		current.Identity,
	) && s.recordAliasesConnected(record)
}

func provenanceWorkspaceMatchesLive(recorded, live Workspace) bool {
	if recorded.Generation != "" {
		return live.Generation == recorded.Generation
	}
	return live.Branch == recorded.Branch
}

func matchingProvenanceWorkspace(byPath map[string]Workspace, record Provenance) (Workspace, bool) {
	workspace, ok := byPath[utils.CanonicalPath(record.Workspace.Path)]
	if !ok || workspace.State == workspaceMissing ||
		!provenanceWorkspaceMatchesLive(record.Workspace, workspace) {
		return Workspace{}, false
	}
	identities := ProvenanceRepositoryIdentities(record)
	protected := protectedWorkspaceEndpoint(workspace, nil)
	candidate := workspace
	candidate.Path = record.Workspace.Path
	candidate.SessionName = record.Workspace.SessionName
	candidate = protectedWorkspaceEndpointForBranch(
		candidate,
		record.Workspace.Branch,
		identities,
	)
	if candidate.TmuxSocketName != "" {
		return candidate, true
	}
	return protected, true
}

func protectedWorkspaceEndpoint(
	workspace Workspace,
	repositoryIdentities []string,
) Workspace {
	return protectedWorkspaceEndpointForBranch(
		workspace,
		workspace.Branch,
		repositoryIdentities,
	)
}

func protectedWorkspaceEndpointForBranch(
	workspace Workspace,
	sessionBranch string,
	repositoryIdentities []string,
) Workspace {
	workspace.TmuxSocketName = ""
	workspace.TmuxAttachMode = models.TmuxAttachProtected
	for _, identity := range repositoryIdentities {
		info, valid := repositoryurl.CanonicalRepositoryInfo(identity)
		if !valid || !tmux.MatchesWorkspaceSessionName(
			workspace.SessionName,
			info,
			sessionBranch,
			workspace.Path,
		) {
			continue
		}
		workspace.TmuxSocketName = tmux.ProtectedWorkspaceSocketName(
			workspace.SessionName,
			workspace.Path,
		)
		break
	}
	return workspace
}

func (s *Service) provenanceSourceMatches(record Provenance, pr PullRequest) bool {
	if !ProvenanceComplete(record) || record.SourceBranch != pr.Source.Name {
		return false
	}
	if EqualRepositoryIdentity(record.SourceRepo, pr.Source.Repository.Identity) {
		return true
	}
	return ProvenanceHasRepositoryIdentity(
		record,
		record.SourceRepo,
	) && EqualRepositoryIdentity(
		pr.Source.Repository.Identity,
		pr.Repository.Identity,
	) && s.hasProjectIdentity(
		pr.Repository.Identity,
	) && s.recordAliasesConnected(record)
}

// ProvenanceComplete reports whether the recorded import finished. Every kwt
// version refuses to reuse a record without its source, so an older one also
// treats an unfinished import as unusable.
func ProvenanceComplete(record Provenance) bool {
	return strings.TrimSpace(record.SourceRepo) != "" && strings.TrimSpace(record.SourceBranch) != ""
}

// UnfinishedImportError explains how to clear the checkout that an unfinished
// import left at path. The command names the path because it may be run from
// another repository that has a similar branch.
func UnfinishedImportError(path string) *Error {
	quoted := "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	if runtime.GOOS == "windows" {
		quoted = `"` + path + `"`
	}
	return NewError(CodeConflict,
		fmt.Sprintf(
			"an earlier pull-request import did not finish and left a checkout; check it for work to keep, remove it with kwt remove -g %s, then import again",
			quoted,
		),
		false, nil)
}

func (s *Service) recordRepositoryMatches(
	record Provenance,
	current string,
) bool {
	if EqualRepositoryIdentity(record.Repository, current) {
		return true
	}
	return ProvenanceHasRepositoryIdentity(
		record,
		record.Repository,
	) && s.hasProjectIdentity(
		current,
	) && s.recordAliasesConnected(record)
}

func (s *Service) hasProjectIdentity(identity string) bool {
	for _, candidate := range s.projectIdentities {
		if EqualRepositoryIdentity(candidate, identity) {
			return true
		}
	}
	return false
}

func (s *Service) recordAliasesConnected(record Provenance) bool {
	for _, identity := range provenanceRepositoryIdentities(record) {
		if s.hasProjectIdentity(identity) {
			return true
		}
	}
	return false
}

func (s *Service) mergedRepositoryAliases(record Provenance) []string {
	identities := provenanceRepositoryIdentities(record)
	for _, identity := range s.projectIdentities {
		identities = appendCanonicalRepositoryIdentity(
			identities,
			identity,
		)
	}
	if len(identities) < 2 {
		return nil
	}
	return identities
}

// ProvenanceHasRepositoryIdentity reports whether identity belongs to the
// canonical repository alias history recorded for an import.
func ProvenanceHasRepositoryIdentity(
	record Provenance,
	identity string,
) bool {
	for _, candidate := range provenanceRepositoryIdentities(record) {
		if EqualRepositoryIdentity(candidate, identity) {
			return true
		}
	}
	return false
}

func provenanceRepositoryIdentities(record Provenance) []string {
	repository, err := RepositoryFromProject(Project{
		Identity: record.Repository,
	})
	if err != nil {
		return nil
	}
	if len(record.RepositoryAliases) == 0 {
		return []string{repository.Identity}
	}
	var identities []string
	for _, identity := range record.RepositoryAliases {
		identities = appendCanonicalRepositoryIdentity(
			identities,
			identity,
		)
	}
	foundRepository := false
	for _, identity := range identities {
		if EqualRepositoryIdentity(identity, repository.Identity) {
			foundRepository = true
			break
		}
	}
	if !foundRepository {
		return nil
	}
	return identities
}

// ProvenanceRepositoryIdentities returns the credential-free repository
// identities connected by a durable import record's alias history.
func ProvenanceRepositoryIdentities(record Provenance) []string {
	identities := provenanceRepositoryIdentities(record)
	if len(identities) != 0 || record.Repository != "" {
		return append([]string(nil), identities...)
	}
	identities = appendCanonicalRepositoryIdentity(
		identities, record.Project.Identity,
	)
	identities = appendCanonicalRepositoryIdentity(
		identities, record.Workspace.Repository,
	)
	return identities
}

func appendCanonicalRepositoryIdentity(
	identities []string,
	identity string,
) []string {
	repository, err := RepositoryFromProject(Project{Identity: identity})
	if err != nil {
		return identities
	}
	for _, candidate := range identities {
		if EqualRepositoryIdentity(candidate, repository.Identity) {
			return identities
		}
	}
	return append(identities, repository.Identity)
}

// RepositoryFromProject validates and parses a GitHub project identity.
func RepositoryFromProject(project Project) (Repository, error) {
	identity := NormalizeRepositoryIdentity(project.Identity)
	parts := strings.Split(identity, "/")
	if len(parts) != 3 || parts[0] != "github.com" || parts[1] == "" || parts[2] == "" {
		return Repository{}, NewError(CodeUnsupportedProvider,
			fmt.Sprintf("project %q is not a supported GitHub repository identity", project.Identity), false, nil)
	}
	return Repository{
		Provider: "github", Identity: identity, Host: parts[0], Owner: parts[1], Name: parts[2],
	}, nil
}

func ParseSelector(selector, repository string) (int, error) {
	number, selectorRepository, err := parseSelector(selector)
	if err != nil {
		return 0, err
	}
	if selectorRepository != "" &&
		!EqualRepositoryIdentity(selectorRepository, repository) {
		return 0, NewError(
			CodeInvalidSelector,
			"pull-request selector does not match the selected repository",
			false,
			nil,
		)
	}
	return number, nil
}

// ParseSelectorNumber validates a selector's provider syntax and returns its
// pull-request number without authorizing its repository identity.
func ParseSelectorNumber(selector string) (int, error) {
	number, _, err := parseSelector(selector)
	return number, err
}

func parseSelector(selector string) (int, string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return 0, "", NewError(
			CodeInvalidSelector,
			"pull-request selector is empty",
			false,
			nil,
		)
	}
	if number, err := strconv.Atoi(selector); err == nil && number > 0 {
		return number, "", nil
	}
	if strings.HasPrefix(strings.ToLower(selector), "github:") {
		identity, numberText, ok := strings.Cut(selector[len("github:"):], "#")
		parts := strings.Split(NormalizeRepositoryIdentity(identity), "/")
		if ok && len(parts) == 3 && parts[0] == "github.com" &&
			parts[1] != "" && parts[2] != "" {
			if number, err := strconv.Atoi(numberText); err == nil && number > 0 {
				return number, strings.Join(parts, "/"), nil
			}
		}
	}
	parsed, err := url.Parse(selector)
	if err == nil && strings.EqualFold(parsed.Host, "github.com") {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) == 4 && parts[0] != "" && parts[1] != "" &&
			strings.EqualFold(parts[2], "pull") {
			if number, convertErr := strconv.Atoi(parts[3]); convertErr == nil && number > 0 {
				return number, NormalizeRepositoryIdentity(
					"github.com/" + parts[0] + "/" + parts[1],
				), nil
			}
		}
	}
	return 0, "", NewError(
		CodeInvalidSelector,
		"pull-request selector does not match the selected repository",
		false,
		nil,
	)
}

func importBranchName(pr PullRequest) string {
	var out strings.Builder
	lastDash := false
	for _, r := range pr.Source.Name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			out.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash {
			out.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(out.String(), "-.")
	if slug == "" {
		slug = "head"
	}
	if len(slug) > 80 {
		end := 80
		for end > 0 && !utf8.RuneStart(slug[end]) {
			end--
		}
		slug = strings.TrimRight(slug[:end], "-.")
		if strings.HasSuffix(strings.ToLower(slug), ".lock") {
			slug = slug[:len(slug)-len(".lock")] + "-lock"
		}
	}
	return fmt.Sprintf("pr-%d-%s", pr.Number, slug)
}
