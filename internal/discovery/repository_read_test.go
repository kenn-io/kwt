package discovery

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

func TestUnresponsiveRepositoryCostsOneWaitAndKeepsOthers(t *testing.T) {
	root := t.TempDir()
	// More stalled worktrees than workers, so waiting per worktree would show.
	stalled := make([]worktreeCandidate, 2*maxRepositoryReads)
	for index := range stalled {
		name := strconv.Itoa(index)
		stalled[index] = worktreeCandidate{
			path:   filepath.Join(root, "base", "stalled-"+name),
			gitDir: filepath.Join(root, "stalled", ".git", "worktrees", name),
		}
	}
	healthy := worktreeCandidate{
		path:   filepath.Join(root, "base", "healthy"),
		gitDir: filepath.Join(root, "healthy", ".git", "worktrees", "healthy"),
	}
	repositories := groupCandidates(t.Context(), append([]worktreeCandidate{healthy}, stalled...))
	require.Len(t, repositories, 2)

	synctest.Test(t, func(t *testing.T) {
		responds, stalledReads := false, 0
		load := func() (map[string]snapshottedWorktree, time.Duration) {
			start := time.Now()
			snapshots, err := readCandidateRepositories(t.Context(), repositories, func(
				ctx context.Context, candidates []worktreeCandidate,
			) (map[string]snapshottedWorktree, error) {
				if len(candidates) > 1 {
					stalledReads++
					if !responds {
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				result := make(map[string]snapshottedWorktree)
				for _, candidate := range candidates {
					result[utils.PathKey(candidate.path)] = snapshottedWorktree{worktree: models.Worktree{Path: candidate.path}}
				}
				return result, nil
			})
			require.NoError(t, err)
			require.Len(t, snapshots, len(stalled)+1)
			assert.False(t, snapshots[utils.PathKey(healthy.path)].worktree.Unreadable)
			return snapshots, time.Since(start)
		}

		snapshots, waited := load()
		assert.Equal(t, repositoryReadTimeout, waited)
		for _, candidate := range stalled {
			worktree := snapshots[utils.PathKey(candidate.path)].worktree
			assert.True(t, worktree.Unreadable)
			assert.Contains(t, worktree.UnreadableReason, "did not respond")
		}

		_, waited = load()
		assert.Zero(t, waited)
		assert.Equal(t, 1, stalledReads)

		responds = true
		time.Sleep(unresponsiveRetryDelay)
		snapshots, _ = load()
		assert.False(t, snapshots[utils.PathKey(stalled[0].path)].worktree.Unreadable)
	})
}
