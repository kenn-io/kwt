package pullrequest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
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
	ImportPullRequest(context.Context, PullRequest, string) (Workspace, error)
	Rollback(context.Context, Workspace) error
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
	links             Store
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
	paths := workspacePaths(workspaces)
	records := make(map[string]Provenance)
	if err := s.store.View(ctx, func(current map[string]Provenance) error {
		for key, record := range current {
			records[key] = record
		}
		return nil
	}); err != nil {
		return nil, NewError(CodeWorkspaceCreation, "failed to read pull-request provenance", false, err)
	}
	linkRecords, err := s.loadLinks(ctx)
	if err != nil {
		return nil, err
	}
	for i := range prs {
		prs[i].Source.IsFork = !EqualRepositoryIdentity(prs[i].Source.Repository.Identity, prs[i].Repository.Identity)
		_, record, ok := s.findProvenance(records, prs[i])
		if ok && s.sameProjectClone(record, project) &&
			s.provenanceSourceMatches(record, prs[i]) {
			if workspace, live := matchingProvenanceWorkspace(paths, record); live {
				prs[i].Imported = true
				prs[i].Workspace = &workspace
			}
		}
		if !prs[i].Imported {
			if workspace, linked := s.linkedWorkspaceFromRecords(linkRecords, project, prs[i], paths); linked {
				prs[i].Linked = true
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
	pr, err := s.resolvePullRequest(ctx, repository, selector)
	if err != nil {
		return result, err
	}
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
	var created *Workspace
	cleanupReason := "workspace created but provenance could not be persisted"

	// Project claim and registry lease precede this provenance lock. Listing
	// takes a short repository scope; import then takes its own scope and
	// releases it before provenance persistence. No scope spans this callback.
	err = s.store.Update(ctx, func(records map[string]Provenance) error {
		workspaces, listErr := s.backend.ListWorkspaces(ctx)
		if listErr != nil {
			return NewError(CodeWorkspaceCreation, "failed to inspect project workspaces", false, listErr)
		}
		byPath := workspacePaths(workspaces)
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
		recordKey, record, ok := s.findProvenance(records, pr)
		if ok {
			if !s.sameProjectClone(record, project) {
				return NewError(
					CodeConflict,
					"pull request is recorded for a different project clone",
					false, nil,
				)
			}
			if workspace, live := matchingProvenanceWorkspace(byPath, record); live {
				if !provenanceSourceComplete(record) {
					return NewError(CodeConflict,
						"existing import has incomplete source provenance", false, nil)
				}
				if !s.provenanceSourceMatches(record, pr) {
					return NewError(CodeConflict,
						"pull-request source repository or branch changed after import", false, nil)
				}
				if recordKey != pr.ID {
					delete(records, recordKey)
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
				records[pr.ID] = record
				result = ImportResult{Status: ImportExisting, PullRequest: pr, Project: project, Workspace: workspace}
				result.PullRequest.Imported = true
				result.PullRequest.Workspace = &result.Workspace
				return nil
			}
			if recordKey != pr.ID {
				delete(records, recordKey)
			}
		}

		// A branch switch can make an old link visible again after import.
		// As in List, a live protected import takes precedence.
		if workspace, linked, linkErr := s.linkedWorkspace(ctx, project, pr, byPath); linkErr != nil {
			return linkErr
		} else if linked {
			result = linkedResult(pr, project, workspace)
			return nil
		}

		workspace, createErr := s.backend.ImportPullRequest(ctx, pr, branch)
		if createErr != nil {
			if workspace.Path != "" || workspace.Branch != "" {
				if workspace.preserveOnImportError {
					return NewError(
						CodeWorkspaceCreation,
						fmt.Sprintf(
							"pull-request lifecycle preserved path %q and branch %q; manual cleanup is required",
							workspace.Path, workspace.Branch,
						),
						false, createErr,
					)
				}
				created = &workspace
				cleanupReason = "workspace setup failed"
			}
			return AsError(createErr, CodeWorkspaceCreation, "failed to create pull-request workspace")
		}
		workspace = protectedWorkspaceEndpoint(
			workspace,
			[]string{pr.Repository.Identity, project.Identity},
		)
		created = &workspace

		records[pr.ID] = s.newProvenance(project, pr, workspace)
		result = ImportResult{Status: ImportCreated, PullRequest: pr, Project: project, Workspace: workspace}
		result.PullRequest.Imported = true
		result.PullRequest.Workspace = &result.Workspace
		return nil
	})
	if err != nil {
		if created != nil {
			// Provenance is released; project and registry leases still apply.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			rollbackErr := s.backend.Rollback(cleanupCtx, *created)
			cancel()
			if rollbackErr != nil {
				return ImportResult{}, NewError(CodeWorkspaceCreation,
					fmt.Sprintf("%s and rollback failed; manual cleanup is required at %s for branch %q", cleanupReason, created.Path, created.Branch),
					false, errors.Join(err, rollbackErr))
			}
			var typed *Error
			if errors.As(err, &typed) {
				return ImportResult{}, NewError(
					typed.Code,
					typed.Message+"; "+cleanupReason+"; rolled it back",
					typed.Retryable,
					err,
				)
			}
			return ImportResult{}, NewError(CodeWorkspaceCreation, cleanupReason+"; rolled it back", false, err)
		}
		return ImportResult{}, AsError(err, CodeWorkspaceCreation, "pull-request import failed")
	}
	return result, err
}

func (s *Service) resolvePullRequest(ctx context.Context, repository Repository, selector string) (PullRequest, error) {
	number, err := ParseSelector(selector, repository.Identity)
	if err != nil {
		return PullRequest{}, err
	}
	pr, err := s.provider.Get(ctx, repository, number)
	if err != nil {
		return PullRequest{}, err
	}
	if !EqualRepositoryIdentity(pr.Repository.Identity, repository.Identity) {
		return PullRequest{}, NewError(CodeRepositoryMismatch,
			fmt.Sprintf("pull request belongs to %s, not project %s", pr.Repository.Identity, repository.Identity),
			false, nil)
	}
	if strings.TrimSpace(pr.Source.Repository.Identity) == "" || strings.TrimSpace(pr.Source.Name) == "" {
		return PullRequest{}, NewError(CodeInaccessibleHead, "pull-request head repository or branch is unavailable", false, nil)
	}
	pr.Source.IsFork = !EqualRepositoryIdentity(pr.Source.Repository.Identity, pr.Repository.Identity)
	return pr, nil
}

func (s *Service) newProvenance(project Project, pr PullRequest, workspace Workspace) Provenance {
	return Provenance{
		PullRequestID: pr.ID, Provider: pr.Provider, Repository: pr.Repository.Identity,
		RepositoryAliases: s.mergedRepositoryAliases(Provenance{Repository: pr.Repository.Identity}),
		Number:            pr.Number, URL: pr.URL, HeadSHA: pr.HeadSHA,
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
	// Workspace creation precedes its provenance commit. Read provenance first
	// so a concurrent import cannot pair a new record with an older workspace
	// snapshot and select a reassociation branch for a live import.
	workspaces, err := s.backend.ListWorkspaces(ctx)
	if err != nil {
		return "", NewError(
			CodeWorkspaceCreation,
			"failed to inspect project workspaces",
			false,
			err,
		)
	}
	return s.importBranchFromState(records, workspacePaths(workspaces), project, pr), nil
}

func (s *Service) importBranchFromState(
	records map[string]Provenance,
	byPath map[string]Workspace,
	project Project,
	pr PullRequest,
) string {
	_, record, ok := s.findProvenance(records, pr)
	if !ok || !s.sameProjectClone(record, project) {
		return importBranchName(pr)
	}
	if _, live := matchingProvenanceWorkspace(byPath, record); live {
		return record.Workspace.Branch
	}
	return reassociationBranchName(pr, record.Workspace)
}

func reassociationBranchName(pr PullRequest, workspace Workspace) string {
	association := strings.Join([]string{
		workspace.ID,
		workspace.Branch,
		utils.CanonicalPath(workspace.Path),
		workspace.Generation,
	}, "\x00")
	return importBranchName(pr) + "-" + template.ShortHash(association)
}

func (s *Service) findProvenance(
	records map[string]Provenance,
	pr PullRequest,
) (string, Provenance, bool) {
	if record, ok := records[pr.ID]; ok {
		return pr.ID, record, true
	}
	for key, record := range records {
		if record.Number != pr.Number ||
			!s.recordRepositoryMatches(record, pr.Repository.Identity) {
			continue
		}
		if record.Provider != "" && !strings.EqualFold(record.Provider, pr.Provider) {
			continue
		}
		return key, record, true
	}
	return "", Provenance{}, false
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
	if !ok || !provenanceWorkspaceMatchesLive(record.Workspace, workspace) {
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
	if !provenanceSourceComplete(record) || record.SourceBranch != pr.Source.Name {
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

func provenanceSourceComplete(record Provenance) bool {
	return strings.TrimSpace(record.SourceRepo) != "" && strings.TrimSpace(record.SourceBranch) != ""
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
