package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

func TransitionProjectRegistration(
	ctx context.Context,
	home string,
	expansion ExpansionContext,
	project models.Project,
	mutation func() error,
) error {
	_, err := transitionProjectRegistration(
		ctx, home, expansion, project,
		func() (struct{}, error) { return struct{}{}, mutation() },
	)
	return err
}

func TransitionProjectRegistrationWithIdentity(
	ctx context.Context,
	home string,
	expansion ExpansionContext,
	project models.Project,
	mutation func() (InventoryProject, error),
) (InventoryProject, error) {
	return transitionProjectRegistration(ctx, home, expansion, project, mutation)
}

func transitionProjectRegistration[T any](
	ctx context.Context,
	home string,
	expansion ExpansionContext,
	project models.Project,
	mutation func() (T, error),
) (T, error) {
	var zero T
	if mutation == nil {
		return zero, fmt.Errorf("project registration mutation is required")
	}
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		transition, err := acquireProjectTransitionFence(ctx, home)
		if err != nil {
			return zero, err
		}
		identities, err := projectRegistrationTransitionIdentities(
			ctx, home, expansion, project,
		)
		if err != nil {
			_ = transition.Unlock()
			return zero, err
		}
		projects, err := acquireProjectIdentitySet(ctx, home, transition, project.Path, identities)
		if err != nil {
			_ = transition.Unlock()
			return zero, err
		}
		current, err := projectRegistrationTransitionIdentities(
			ctx, home, expansion, project,
		)
		if err == nil && slices.Equal(identities, current) {
			registered, mutationErr := mutation()
			return registered, errors.Join(
				mutationErr,
				releaseProjectIdentitySet(projects),
				transition.Unlock(),
			)
		}
		releaseErr := errors.Join(
			releaseProjectIdentitySet(projects),
			transition.Unlock(),
		)
		if err != nil || releaseErr != nil {
			return zero, errors.Join(err, releaseErr)
		}
	}
}

func projectRegistrationTransitionIdentities(
	ctx context.Context,
	home string,
	expansion ExpansionContext,
	project models.Project,
) ([]string, error) {
	snapshot, err := config.LoadGlobalSnapshotAtWithExpansion(
		home, expansion.expandPath,
	)
	if err != nil {
		return nil, err
	}
	effectivePath, err := utils.ExpandExistingPath(project.Path, expansion.expandPath)
	if err != nil {
		return nil, err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(effectivePath); resolveErr == nil {
		effectivePath = resolved
	}
	next := config.ProjectRegistration{
		Persisted: project,
		Effective: project,
	}
	next.Effective.Path = effectivePath
	protectedNames := credentials.ProtectedNames(snapshot.Config)
	identity, err := resolveProjectIdentity(ctx, next, protectedNames...)
	if err != nil {
		return nil, err
	}
	identity, err = foldProjectIdentity(identity)
	if err != nil {
		return nil, err
	}
	pathIdentity, err := pathLifecycleIdentity(next.Effective.Path)
	if err != nil {
		return nil, err
	}
	identities := []string{identity, pathIdentity}
	for _, registration := range snapshot.Projects {
		if !projectRegistrationUpdateMatches(registration, next) {
			continue
		}
		identity, identityErr := resolveProjectIdentity(
			ctx, registration, protectedNames...,
		)
		if identityErr != nil {
			return nil, identityErr
		}
		identity, identityErr = foldProjectIdentity(identity)
		if identityErr != nil {
			return nil, identityErr
		}
		identities = append(identities, identity)
		if registration.Effective.Path != "" {
			pathIdentity, identityErr := pathLifecycleIdentity(registration.Effective.Path)
			if identityErr != nil {
				return nil, identityErr
			}
			identities = append(identities, pathIdentity)
		}
	}
	slices.Sort(identities)
	return slices.Compact(identities), nil
}

func projectRegistrationUpdateMatches(
	current config.ProjectRegistration,
	next config.ProjectRegistration,
) bool {
	if current.Effective.Path != "" && next.Effective.Path != "" &&
		utils.PathKey(current.Effective.Path) == utils.PathKey(next.Effective.Path) {
		return true
	}
	currentIdentity, currentOK := repositoryurl.CanonicalRepositoryIdentity(
		current.Persisted.Repository,
	)
	nextIdentity, nextOK := repositoryurl.CanonicalRepositoryIdentity(
		next.Persisted.Repository,
	)
	if currentOK && nextOK {
		return repositoryurl.FoldRepositoryIdentity(currentIdentity) ==
			repositoryurl.FoldRepositoryIdentity(nextIdentity)
	}
	return current.Persisted.Repository != "" &&
		current.Persisted.Repository == next.Persisted.Repository
}

// acquireProjectIdentitySet takes the lock of every identity. The caller holds
// transition and still holds it on success.
//
// While another command holds one of the locks, this waits with every lock
// released, transition included, so a busy project never blocks the others. A
// registration can change during that wait: callers check it again afterwards.
// Project locks are only ever tried, and only under transition, so a failed
// attempt means a real operation holds the lock and waiters cannot deadlock.
func acquireProjectIdentitySet(
	ctx context.Context,
	home string,
	transition *flock.Flock,
	projectPath string,
	identities []string,
) ([]*flock.Flock, error) {
	projects := make([]*flock.Flock, 0, len(identities))
	for _, identity := range identities {
		folded, err := foldProjectIdentity(identity)
		if err != nil {
			return nil, service.NewError(service.InvalidRequest, err.Error(), false, nil, err)
		}
		digest := sha256.Sum256([]byte(folded))
		lock, err := openProjectLock(home, hex.EncodeToString(digest[:])+".lock")
		if err != nil {
			return nil, err
		}
		projects = append(projects, lock)
	}
	for waiting := false; ; waiting = true {
		locked, err := tryProjectIdentitySet(projects)
		if err != nil {
			return nil, err
		}
		if locked {
			return projects, nil
		}
		if err := transition.Unlock(); err != nil {
			return nil, err
		}
		if !waiting {
			noticeWait(ctx, "another kwt command to finish in "+projectPath)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(projectLockRetryDelay):
		}
		if _, err := transition.TryLockContext(ctx, projectLockRetryDelay); err != nil {
			return nil, err
		}
	}
}

// tryProjectIdentitySet takes every lock without waiting, or none of them.
func tryProjectIdentitySet(projects []*flock.Flock) (bool, error) {
	for index, project := range projects {
		locked, err := project.TryLock()
		if err != nil || !locked {
			return false, errors.Join(err, releaseProjectIdentitySet(projects[:index]))
		}
	}
	return true, nil
}

func releaseProjectIdentitySet(projects []*flock.Flock) error {
	var result error
	for _, project := range slices.Backward(projects) {
		result = errors.Join(result, project.Unlock())
	}
	return result
}
