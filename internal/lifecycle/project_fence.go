package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/utils"
	internalworktree "go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/service"
)

type ProjectClaim struct {
	Registration config.ProjectRegistration
	Identity     string
	Identities   []string
	Expansion    ExpansionContext
	MainPath     string
	Registered   bool
}

func pathLifecycleIdentity(path string) (string, error) {
	info, err := internalworktree.RepositoryInfoFromExactLocalPath(path)
	if err != nil {
		return "", fmt.Errorf("derive project path identity: %w", err)
	}
	if info == nil || info.FullPath == "" {
		return "", fmt.Errorf("derive project path identity: empty identity")
	}
	return info.FullPath, nil
}

// projectLockRetryDelay is how often a waiting command tries a lock again.
const projectLockRetryDelay = 10 * time.Millisecond

type waitNoticeKey struct{}

// WithWaitNotice returns a context whose project lock waits call notice with
// what they wait for, once the first attempt at a lock fails. Waits under any
// other context are silent, so a caller that owns the terminal stays in control
// of it.
func WithWaitNotice(ctx context.Context, notice func(waitingFor string)) context.Context {
	return context.WithValue(ctx, waitNoticeKey{}, notice)
}

func noticeWait(ctx context.Context, waitingFor string) {
	if notice, ok := ctx.Value(waitNoticeKey{}).(func(string)); ok {
		notice(waitingFor)
	}
}

type refuseSetupWaitKey struct{}

// WithoutSetupWait returns a context under which WaitForWorktreeSetup fails at
// once. Setup can take minutes, which is too long for a caller that must stay
// responsive.
func WithoutSetupWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, refuseSetupWaitKey{}, true)
}

// WaitForWorktreeSetup waits while creationActive reports that another command
// still prepares the worktree at path. The caller must not hold the project
// claim, or it would block the other worktrees of the project.
func WaitForWorktreeSetup(ctx context.Context, path string, creationActive func(string) (bool, error)) error {
	if ctx.Value(refuseSetupWaitKey{}) != nil {
		return fmt.Errorf("another kwt command is still setting up or removing %s; try again when it ends", path)
	}
	noticeWait(ctx, "another kwt command to finish setting up "+path)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(projectLockRetryDelay):
		}
		active, err := creationActive(path)
		if err != nil || !active {
			return err
		}
	}
}

func openProjectLock(home string, name string) (*flock.Flock, error) {
	dir := filepath.Join(home, "project-locks")
	if err := safefileio.EnsurePrivateDir(dir); err != nil {
		return nil, fmt.Errorf("secure project lock directory: %w", err)
	}
	return flock.New(filepath.Join(dir, name), flock.SetPermissions(0o600)), nil
}

// acquireProjectTransitionFence takes the machine-wide lock that every project
// operation passes through and every registration change holds. Hold it only for
// short work: anything that waits while holding it blocks every project.
func acquireProjectTransitionFence(ctx context.Context, home string) (*flock.Flock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	transition, err := openProjectLock(home, "registry.lock")
	if err != nil {
		return nil, err
	}
	locked, err := transition.TryLock()
	if err != nil {
		return nil, err
	}
	if locked {
		return transition, nil
	}
	noticeWait(ctx, "another kwt command that is using the project list")
	if _, err := transition.TryLockContext(ctx, projectLockRetryDelay); err != nil {
		return nil, err
	}
	return transition, nil
}

func ObserveProjectClaim(
	ctx context.Context,
	home string,
	effectiveMainPath string,
	expansion ExpansionContext,
) (*ProjectClaim, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := expansion.validate(); err != nil {
		return nil, err
	}
	snapshot, err := config.LoadGlobalSnapshotAtWithExpansion(home, expansion.expandPath)
	if err != nil {
		return nil, err
	}
	var match *config.ProjectRegistration
	for index := range snapshot.Projects {
		candidate := &snapshot.Projects[index]
		if utils.PathKey(candidate.Effective.Path) != utils.PathKey(effectiveMainPath) {
			continue
		}
		if match != nil {
			return nil, service.NewError(
				service.UnregistrationFailed,
				"multiple project registrations own the repository",
				false, nil, nil,
			)
		}
		match = candidate
	}
	if match == nil {
		identity, identityErr := pathLifecycleIdentity(effectiveMainPath)
		if identityErr != nil {
			return nil, identityErr
		}
		identities, identityErr := stableProjectIdentitySet(identity)
		if identityErr != nil {
			return nil, identityErr
		}
		return &ProjectClaim{
			Identity:   identity,
			Identities: identities,
			Expansion:  expansion,
			MainPath:   effectiveMainPath,
			Registered: false,
		}, nil
	}
	identity, err := resolveProjectIdentity(
		ctx, *match, credentials.ProtectedNames(snapshot.Config)...,
	)
	if err != nil {
		return nil, service.NewError(service.Internal, "internal failure", false, nil, err)
	}
	pathIdentity, err := pathLifecycleIdentity(effectiveMainPath)
	if err != nil {
		return nil, err
	}
	identities, err := stableProjectIdentitySet(identity, pathIdentity)
	if err != nil {
		return nil, err
	}
	return &ProjectClaim{
		Registration: *match,
		Identity:     identity,
		Identities:   identities,
		Expansion:    expansion,
		MainPath:     effectiveMainPath,
		Registered:   true,
	}, nil
}

func stableProjectIdentitySet(identities ...string) ([]string, error) {
	stable := make([]string, 0, len(identities))
	for _, identity := range identities {
		folded, err := foldProjectIdentity(identity)
		if err != nil {
			return nil, err
		}
		stable = append(stable, folded)
	}
	slices.Sort(stable)
	return slices.Compact(stable), nil
}

func AcquireProjectClaim(
	ctx context.Context,
	home string,
	claim *ProjectClaim,
) (func() error, error) {
	return acquireProjectClaim(ctx, home, claim, false, false)
}

func AcquireRequiredProjectClaim(
	ctx context.Context,
	home string,
	claim *ProjectClaim,
) (func() error, error) {
	return acquireProjectClaim(ctx, home, claim, true, false)
}

// AcquireRequiredProjectClaimWithTransition keeps project registration changes fenced
// until the caller completes its short operation.
func AcquireRequiredProjectClaimWithTransition(ctx context.Context, home string, claim *ProjectClaim) (func() error, error) {
	return acquireProjectClaim(ctx, home, claim, true, true)
}

func acquireProjectClaim(
	ctx context.Context,
	home string,
	claim *ProjectClaim,
	required bool,
	holdTransition bool,
) (func() error, error) {
	if claim == nil {
		if required {
			return nil, registrationChanged(nil)
		}
		return func() error { return nil }, nil
	}
	transition, err := acquireProjectTransitionFence(ctx, home)
	if err != nil {
		return nil, err
	}
	matched, matchErr := projectClaimMatches(ctx, home, claim)
	if matchErr != nil || !matched {
		_ = transition.Unlock()
		return nil, registrationChanged(matchErr)
	}
	identities := claim.Identities
	if len(identities) == 0 {
		identities = []string{claim.Identity}
	}
	projects, err := acquireProjectIdentitySet(ctx, home, transition, claim.MainPath, identities)
	if err != nil {
		_ = transition.Unlock()
		return nil, err
	}
	matched, matchErr = projectClaimMatches(ctx, home, claim)
	if matchErr == nil && matched && holdTransition {
		return func() error { return errors.Join(releaseProjectIdentitySet(projects), transition.Unlock()) }, nil
	}
	transitionErr := transition.Unlock()
	if matchErr == nil && matched && transitionErr == nil {
		return func() error { return releaseProjectIdentitySet(projects) }, nil
	}
	_ = releaseProjectIdentitySet(projects)
	return nil, registrationChanged(errors.Join(matchErr, transitionErr))
}

func projectClaimMatches(
	ctx context.Context,
	home string,
	claim *ProjectClaim,
) (bool, error) {
	current, err := config.LoadGlobalSnapshotAtWithExpansion(
		home,
		claim.Expansion.expandPath,
	)
	if err != nil {
		return false, err
	}
	if !claim.Registered {
		for _, candidate := range current.Projects {
			if utils.PathKey(candidate.Effective.Path) == utils.PathKey(claim.MainPath) {
				return false, nil
			}
		}
		identity, identityErr := pathLifecycleIdentity(claim.MainPath)
		if identityErr != nil {
			return false, identityErr
		}
		return claim.Identity == identity, nil
	}
	for _, candidate := range current.Projects {
		if !candidate.SamePersistedEntry(claim.Registration) {
			continue
		}
		if utils.PathKey(candidate.Effective.Path) != utils.PathKey(claim.MainPath) {
			return false, nil
		}
		currentPathIdentity, pathErr := pathLifecycleIdentity(candidate.Effective.Path)
		if pathErr != nil {
			return false, pathErr
		}
		claimedPathIdentity, pathErr := pathLifecycleIdentity(claim.MainPath)
		if pathErr != nil {
			return false, pathErr
		}
		if !EqualProjectIdentity(currentPathIdentity, claimedPathIdentity) {
			return false, nil
		}
		identity, identityErr := resolveProjectIdentity(
			ctx, candidate, credentials.ProtectedNames(current.Config)...,
		)
		if identityErr != nil {
			return false, identityErr
		}
		return EqualProjectIdentity(identity, claim.Identity), nil
	}
	return false, nil
}

func registrationChanged(cause error) error {
	return service.NewError(
		service.RegistrationChanged,
		"the project registration changed before the operation began",
		true, nil, cause,
	)
}
