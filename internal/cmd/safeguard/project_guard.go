// Package safeguard holds the checks and locks that keep commands from changing
// or opening the wrong project, worktree, or unreviewed checkout.
package safeguard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/status"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

// EstablishDirectorySession establishes a Core directory workspace
// while holding the guards worktree removal takes on the checkout containing
// it, so removal either sees the new terminal or finishes first. Directory
// identity stays path-based; establish receives the checkout's generation for
// the terminal to record, or "" for a checkout without one. kwt never writes a
// generation marker for a directory workspace.
func EstablishDirectorySession(ctx context.Context, cfg *models.Config, path string, establish func(string) error) error {
	if !cfg.Workspace.UsesCore() {
		return establish("")
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	names := credentials.ProtectedNames(cfg)
	checkout, repo, err := containingCheckout(ctx, resolvedPath, names)
	if err != nil {
		return err
	}
	if repo == nil {
		return establish("")
	}
	SameComparablePath := func() error {
		current, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if current != resolvedPath {
			return fmt.Errorf("directory workspace path changed before establishment: %s", path)
		}
		return nil
	}
	// Without a marker the launch runs under the repository lock, so inventory
	// cannot assign a generation and removal cannot run until it is visible.
	// No marker is created.
	generation := ""
	err = repo.WithLock(ctx, func(scope *shared.Scope) error {
		var readErr error
		generation, readErr = scope.ReadIdentity(ctx, checkout, "kwt-generation")
		if !errors.Is(readErr, shared.ErrWorktreeGenerationNotFound) {
			return readErr
		}
		if err := SameComparablePath(); err != nil {
			return err
		}
		return establish("")
	})
	if err != nil || generation == "" {
		return err
	}
	return RunWorktreeOperation(ctx, checkout, func(mainPath string, _ []models.Project) error {
		return WithCurrentIdentity(ctx, mainPath, checkout, generation, func() error {
			if err := SameComparablePath(); err != nil {
				return err
			}
			return establish(generation)
		})
	})
}

// containingCheckout finds the one linked checkout at or above path, or the
// checkout rooted at path itself.
func containingCheckout(ctx context.Context, path string, names []string) (string, *shared.Repository, error) {
	checkout := ""
	var repo *shared.Repository
	for candidate := path; ; {
		candidateRepo, err := observeDirectoryLinkedCheckout(ctx, candidate, names, candidate == path)
		if err != nil {
			return "", nil, err
		}
		if candidateRepo != nil {
			if checkout != "" {
				return "", nil, fmt.Errorf("directory workspace is inside multiple linked checkouts: %s", path)
			}
			checkout, repo = candidate, candidateRepo
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			break
		}
		candidate = parent
	}
	if checkout != "" {
		return checkout, repo, nil
	}
	// A selected checkout root may be a main or standalone checkout.
	if _, err := os.Stat(filepath.Join(path, ".git")); errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	} else if err != nil {
		return "", nil, err
	}
	repo, err := git.NewWithContext(ctx, path).WorktreeRepository(ctx, names)
	if err != nil {
		return "", nil, err
	}
	return path, repo, nil
}

// observeDirectoryLinkedCheckout is advisory; the selected generation is
// revalidated under the repository guard before the workspace is established.
func observeDirectoryLinkedCheckout(ctx context.Context, candidate string, names []string, selected bool) (*shared.Repository, error) {
	info, err := os.Lstat(filepath.Join(candidate, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	backlink, err := shared.ReadWorktreeBacklink(ctx, candidate)
	// An unreadable ancestor cannot be inventoried for removal either. The
	// selected root and errors after recognizing a registration remain fatal.
	if !selected && errors.Is(err, os.ErrPermission) {
		return nil, nil
	}
	if err != nil || backlink == "" {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(backlink, "commondir")); errors.Is(err, os.ErrNotExist) || (!selected && errors.Is(err, os.ErrPermission)) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	repo, err := git.NewWithContext(ctx, candidate).WorktreeRepository(ctx, names)
	if err != nil {
		return nil, err
	}
	state, err := repo.ObserveRegistration(ctx, candidate, "")
	if err != nil {
		return nil, err
	}
	if !state.Live {
		return nil, fmt.Errorf("cannot verify linked checkout registration for %s", candidate)
	}
	return repo, nil
}

func EstablishWorktreeSession(
	ctx context.Context,
	worktreePath string,
	expectedGeneration string,
	protectedNames []string,
	establish func(string) error,
) (string, error) {
	var sessionName string
	err := RunWorktreeOperation(ctx, worktreePath, func(mainPath string, projects []models.Project) error {
		var establishErr error
		sessionName, establishErr = WithCurrentSession(ctx, mainPath, worktreePath, expectedGeneration, projects, protectedNames, establish)
		return establishErr
	})
	return sessionName, err
}

func RunWorktreeOperation(ctx context.Context, worktreePath string, operation func(string, []models.Project) error) error {
	if err := status.CheckWorktreeRoot(ctx, worktreePath); err != nil {
		return fmt.Errorf("cannot use %s: %w", worktreePath, err)
	}
	mainPath, err := git.NewWithContext(ctx, worktreePath).GetMainRepositoryPath()
	if err != nil {
		return fmt.Errorf("resolve selected repository root: %w", err)
	}
	home, err := config.CanonicalHome()
	if err != nil {
		return err
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return err
	}
	return runOnWorktree(ctx, worktreePath, func() (*ProjectOperation, error) {
		return ObserveProject(ctx, home, mainPath, expansion)
	}, func(guard *ProjectOperation) error {
		projects := []models.Project(nil)
		if guard.Claim != nil {
			projects = []models.Project{guard.Claim.Registration.Effective}
		}
		return operation(mainPath, projects)
	})
}

func WithCurrentSession(
	ctx context.Context,
	mainPath string,
	worktreePath string,
	expectedGeneration string,
	projects []models.Project,
	protectedNames []string,
	establish func(string) error,
) (string, error) {
	var sessionName string
	err := WithCurrentIdentity(ctx, mainPath, worktreePath, expectedGeneration, func() error {
		var err error
		sessionName, _, err = lifecycle.ResolveCurrentWorktreeSessionIdentity(
			ctx,
			worktreePath,
			projects,
			protectedNames,
		)
		if err != nil {
			return err
		}
		return establish(sessionName)
	})
	return sessionName, err
}

func WithCurrentIdentity(ctx context.Context, mainPath, worktreePath, expectedGeneration string, operation func() error) error {
	repo, err := git.NewWithContext(ctx, mainPath).WorktreeRepository(ctx, nil)
	if err != nil {
		return err
	}
	return repo.WithIdentity(ctx, worktreePath, shared.IdentityPolicy{FileName: "kwt-generation", Value: expectedGeneration}, func(*shared.Scope) error {
		return operation()
	})
}

type ProjectOperation struct {
	Home     string
	Claim    *lifecycle.ProjectClaim
	required bool
}

func ObserveRequiredProject(
	ctx context.Context,
	home string,
	mainPath string,
	expansion kwt.ExpansionContext,
	expectedIdentities ...string,
) (*ProjectOperation, error) {
	guard, err := ObserveProject(ctx, home, mainPath, expansion)
	if err != nil {
		return nil, err
	}
	if guard.Claim == nil || !guard.Claim.Registered || !ClaimHasIdentity(
		guard.Claim, expectedIdentities,
	) {
		return nil, service.NewError(
			service.RegistrationChanged,
			"the project registration changed before the operation began",
			true, nil, nil,
		)
	}
	guard.required = true
	return guard, nil
}

func ObserveExpectedProject(
	ctx context.Context,
	home string,
	mainPath string,
	expansion kwt.ExpansionContext,
	expectedIdentity string,
	expectedRegistration string,
) (*ProjectOperation, error) {
	if !config.ValidProjectRegistrationFingerprint(expectedRegistration) {
		return nil, service.NewError(
			service.InvalidRequest,
			"expected project registration fingerprint is invalid",
			false, nil, nil,
		)
	}
	guard, err := ObserveRequiredProject(
		ctx, home, mainPath, expansion, expectedIdentity,
	)
	if err != nil {
		return nil, err
	}
	actualRegistration, err := guard.Claim.Registration.Fingerprint()
	if err != nil || actualRegistration != expectedRegistration {
		return nil, service.NewError(
			service.RegistrationChanged,
			"the project registration changed before the operation began",
			true, nil, err,
		)
	}
	return guard, nil
}

func ClaimHasIdentity(
	claim *lifecycle.ProjectClaim,
	expected []string,
) bool {
	if claim == nil || len(expected) == 0 {
		return false
	}
	for _, identity := range expected {
		if lifecycle.EqualProjectIdentity(
			repositoryurl.NormalizeGitHubAuthority(claim.Identity),
			repositoryurl.NormalizeGitHubAuthority(identity),
		) {
			return true
		}
	}
	return false
}

var BeforeAcquire = func() {}

func ObserveProject(
	ctx context.Context,
	home string,
	mainPath string,
	expansion kwt.ExpansionContext,
) (*ProjectOperation, error) {
	claim, err := lifecycle.ObserveProjectClaim(
		ctx, home, mainPath, expansion,
	)
	if err != nil {
		return nil, err
	}
	return &ProjectOperation{Home: home, Claim: claim}, nil
}

func (g *ProjectOperation) Run(
	ctx context.Context,
	mutation func() error,
) error {
	return g.RunReleasable(ctx, func(func()) error { return mutation() })
}

// RunOnWorktree is Run for a mutation of the checkout at path. It waits for a
// running setup of that checkout, and then still requires the registration that
// g observed.
func (g *ProjectOperation) RunOnWorktree(ctx context.Context, path string, mutation func() error) error {
	return runOnWorktree(ctx, path,
		func() (*ProjectOperation, error) { return g, nil },
		func(*ProjectOperation) error { return mutation() },
	)
}

// runOnWorktree runs operation under the project claim once no other command is
// setting up the checkout at path. New setups start under the claim, so none
// can begin while operation runs. observe runs again after each wait, because
// the registration can change in the meantime.
func runOnWorktree(
	ctx context.Context,
	path string,
	observe func() (*ProjectOperation, error),
	operation func(*ProjectOperation) error,
) error {
	reg, registryErr := newRemoteSourceRegistry()
	for {
		guard, err := observe()
		if err != nil {
			return err
		}
		active := false
		err = guard.Run(ctx, func() error {
			// Setup keeps the project claim when it cannot open the registry
			// either, so the claim is enough then.
			if registryErr == nil {
				var err error
				if active, err = reg.CreationActive(path); err != nil || active {
					return err
				}
			}
			return operation(guard)
		})
		if err != nil || !active {
			return err
		}
		if err := lifecycle.WaitForWorktreeSetup(ctx, path, reg.CreationActive); err != nil {
			return err
		}
	}
}

// RunReleasable is Run for a mutation that may give up the project claim before
// it ends. release does nothing after the first call.
func (g *ProjectOperation) RunReleasable(
	ctx context.Context,
	mutation func(release func()) error,
) (err error) {
	BeforeAcquire()
	acquire := lifecycle.AcquireProjectClaim
	if g.required {
		acquire = lifecycle.AcquireRequiredProjectClaim
	}
	release, err := acquire(ctx, g.Home, g.Claim)
	if err != nil {
		return err
	}
	releaseOnce := sync.OnceValue(release)
	defer func() {
		err = errors.Join(err, releaseOnce())
	}()
	return mutation(func() { _ = releaseOnce() })
}

func RegisterProject(
	ctx context.Context,
	project models.Project,
) error {
	_, err := RegisterProjectIdentity(ctx, project)
	return err
}

func RegisterProjectIdentity(
	ctx context.Context,
	project models.Project,
) (kwt.Project, error) {
	home, err := config.CanonicalHome()
	if err != nil {
		return kwt.Project{}, err
	}
	expansion, err := kwt.CaptureExpansionContext()
	if err != nil {
		return kwt.Project{}, err
	}
	canonicalIdentity, err := lifecycle.ResolveProspectiveProjectIdentity(
		ctx, home, expansion, project,
	)
	if err != nil {
		return kwt.Project{}, err
	}
	return lifecycle.TransitionProjectRegistrationWithIdentity(
		ctx,
		home,
		expansion,
		project,
		func() (kwt.Project, error) {
			registered, registerErr := config.RegisterProjectWithIdentity(project)
			if registerErr != nil {
				return kwt.Project{}, registerErr
			}
			return kwt.Project{
				Repository:              canonicalIdentity,
				Name:                    registered.Project.Name,
				Path:                    registered.Project.Path,
				LastTouched:             registered.Project.LastTouched,
				RegistrationFingerprint: registered.Fingerprint,
			}, nil
		},
	)
}
