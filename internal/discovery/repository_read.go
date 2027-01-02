package discovery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.kenn.io/kwt/internal/utils"
	shared "go.kenn.io/kwt/worktree"
)

const (
	// repositoryReadTimeout leaves time for Git after the two checkout probes
	// that listing runs in a row, so a single unresponsive linked worktree does
	// not hide the rest of its repository.
	repositoryReadTimeout = 2*shared.DefaultBacklinkProbeTimeout + 2*time.Second
	// unresponsiveRetryDelay is how long a repository that did not respond is
	// reported without being read again.
	unresponsiveRetryDelay = time.Minute

	maxRepositoryReads = 16
	// maxIdentityReads applies within each repository.
	maxIdentityReads = 8
)

type unresponsiveRepository struct {
	reason  string
	retryAt time.Time
}

// unresponsive holds the repositories that did not respond, by repositoryKey.
var (
	unresponsiveMu sync.Mutex
	unresponsive   = make(map[string]unresponsiveRepository)
)

// ReadRepository runs read for the repository of the checkout at path under one
// time limit. A repository that does not respond gives a
// shared.BacklinkUnreadableError, and so do later calls for any of its
// checkouts, without another wait, until the retry delay has passed. Discard
// what read produced when ReadRepository returns an error.
func ReadRepository(ctx context.Context, path string, read func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if utils.IsPathStalled(path) {
		return &shared.BacklinkUnreadableError{
			Path:   path,
			Reason: utils.ErrPathProbeTimeout.Error(),
			Err:    utils.ErrPathProbeTimeout,
		}
	}
	// A time limit cannot stop a file read that hangs. The probe gives up on one
	// and remembers it, so a hung folder never reaches Git or path resolution.
	gitDir, err := shared.ReadWorktreeBacklink(ctx, path)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if shared.IsBacklinkUnreadable(err) {
		return err
	}
	return readRepository(ctx, repositoryKey(ctx, path, gitDir), path, read)
}

// repositoryKey identifies the repository of a checkout without running Git.
// gitDir is the checkout's Git directory, or "" when path holds the Git files.
func repositoryKey(ctx context.Context, path, gitDir string) string {
	if gitDir == "" {
		return utils.PathKeyBounded(ctx, path)
	}
	return utils.PathKeyBounded(ctx, commonGitDir(gitDir))
}

func commonGitDir(gitDir string) string {
	if parent := filepath.Dir(gitDir); filepath.Base(gitDir) != ".git" && filepath.Base(parent) == "worktrees" {
		return filepath.Dir(parent)
	}
	return gitDir
}

// UncheckedRepositories names what a search by branch in entries leaves out:
// repositories that did not respond and folders that cannot be read.
func UncheckedRepositories(entries []*GlobalWorktreeEntry) []string {
	var unchecked []string
	for _, entry := range entries {
		if !entry.Unreadable || entry.Branch != "" {
			continue
		}
		name := cmp.Or(entry.UnresponsiveRepository, entry.Path)
		if !slices.Contains(unchecked, name) {
			unchecked = append(unchecked, name)
		}
	}
	return unchecked
}

func readRepository(ctx context.Context, key, path string, read func(context.Context) error) error {
	unresponsiveMu.Lock()
	known, ok := unresponsive[key]
	if ok && !time.Now().Before(known.retryAt) {
		delete(unresponsive, key)
		ok = false
	}
	unresponsiveMu.Unlock()
	if ok {
		return &shared.BacklinkUnreadableError{Path: path, Reason: known.reason}
	}

	readCtx, cancel := context.WithTimeout(ctx, repositoryReadTimeout)
	defer cancel()
	err := read(readCtx)
	if err == nil {
		// Lookups that ignore a failed Git call hide the timeout. Their result
		// lacks what Git did not answer, so callers must discard it.
		err = readCtx.Err()
	}
	if err == nil || readCtx.Err() == nil || ctx.Err() != nil {
		return err
	}
	reason := fmt.Sprintf("repository did not respond within %s", repositoryReadTimeout)
	retryDelay := unresponsiveRetryDelay
	if waitErr, ok := errors.AsType[*shared.LockWaitError](err); ok {
		reason = LockWaitMessage(reason, waitErr)
		// The holder can finish at any moment, so spare only the current load.
		retryDelay = repositoryReadTimeout
	}
	unresponsiveMu.Lock()
	unresponsive[key] = unresponsiveRepository{reason: reason, retryAt: time.Now().Add(retryDelay)}
	unresponsiveMu.Unlock()
	// Drop the cause: only this repository timed out, not the caller.
	return &shared.BacklinkUnreadableError{Path: path, Reason: reason}
}

// LockWaitMessage adds the process that holds the worktree lock to message.
func LockWaitMessage(message string, waitErr *shared.LockWaitError) string {
	if waitErr == nil || waitErr.Holder == nil || waitErr.Holder.PID <= 0 {
		return message
	}
	if waitErr.Holder.Command != "" {
		return fmt.Sprintf("%s (worktree lock held by pid %d, %s)", message, waitErr.Holder.PID, waitErr.Holder.Command)
	}
	return fmt.Sprintf("%s (worktree lock held by pid %d)", message, waitErr.Holder.PID)
}

// candidateRepository holds the candidates of one repository, with the main
// worktree first.
type candidateRepository struct {
	key        string
	candidates []worktreeCandidate
}

// RepositoryFolder is how messages name the repository of the checkout at path.
// gitDir is the checkout's Git directory, or "" when path holds the Git files.
func RepositoryFolder(path, gitDir string) string {
	if gitDir == "" {
		return path
	}
	commonDir := commonGitDir(gitDir)
	if base := filepath.Base(commonDir); base == ".git" || base == ".bare" {
		return filepath.Dir(commonDir)
	}
	return commonDir
}

func groupCandidates(ctx context.Context, candidates []worktreeCandidate) []candidateRepository {
	var repositories []candidateRepository
	indexes := make(map[string]int)
	for _, candidate := range candidates {
		key := repositoryKey(ctx, candidate.path, candidate.gitDir)
		index, ok := indexes[key]
		if !ok {
			index = len(repositories)
			indexes[key] = index
			repositories = append(repositories, candidateRepository{key: key})
		}
		group := &repositories[index].candidates
		*group = append(*group, candidate)
		if candidate.isMain {
			(*group)[0], (*group)[len(*group)-1] = (*group)[len(*group)-1], (*group)[0]
		}
	}
	return repositories
}

// readCandidateRepositories reads repositories at the same time and merges their
// snapshots by path key. All candidates of a repository that does not respond
// are unreadable. Any other failure fails the listing.
func readCandidateRepositories(
	ctx context.Context,
	repositories []candidateRepository,
	read func(context.Context, []worktreeCandidate) (map[string]snapshottedWorktree, error),
) (map[string]snapshottedWorktree, error) {
	results := make([]map[string]snapshottedWorktree, len(repositories))
	errs := make([]error, len(repositories))
	forEachBounded(len(repositories), maxRepositoryReads, func(index int) {
		if ctx.Err() != nil {
			return
		}
		repository := repositories[index]
		err := readRepository(ctx, repository.key, repository.candidates[0].path, func(ctx context.Context) error {
			var err error
			results[index], err = read(ctx, repository.candidates)
			return err
		})
		if unreadable, ok := errors.AsType[*shared.BacklinkUnreadableError](err); ok {
			results[index] = make(map[string]snapshottedWorktree, len(repository.candidates))
			for _, candidate := range repository.candidates {
				snapshot := unreadableSnapshot(candidate.path, unreadable.Reason)
				snapshot.unresponsive = RepositoryFolder(candidate.path, candidate.gitDir)
				results[index][utils.PathKeyBounded(ctx, candidate.path)] = snapshot
			}
			return
		}
		errs[index] = err
	})
	if err := ctx.Err(); err != nil {
		for _, readErr := range errs {
			if _, ok := errors.AsType[*shared.LockWaitError](readErr); ok {
				return nil, readErr
			}
		}
		return nil, err
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	snapshots := make(map[string]snapshottedWorktree)
	for _, result := range results {
		for key, snapshot := range result {
			snapshots[key] = snapshot
		}
	}
	return snapshots, nil
}

// forEachBounded calls visit for each index below count, limit at a time.
func forEachBounded(count, limit int, visit func(int)) {
	jobs := make(chan int, count)
	for index := range count {
		jobs <- index
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(count, limit) {
		workers.Go(func() {
			for index := range jobs {
				visit(index)
			}
		})
	}
	workers.Wait()
}
