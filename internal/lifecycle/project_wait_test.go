package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// twoProjectClaims registers a busy and an idle project and observes a claim
// for each.
func twoProjectClaims(t *testing.T) (home string, busy, idle *ProjectClaim) {
	t.Helper()
	home = t.TempDir()
	root := t.TempDir()
	busyPath, idlePath := filepath.Join(root, "busy"), filepath.Join(root, "idle")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[[projects]]\nrepository = 'github.com/acme/busy'\nname = 'busy'\npath = '"+busyPath+"'\n"+
			"[[projects]]\nrepository = 'github.com/acme/idle'\nname = 'idle'\npath = '"+idlePath+"'\n",
	), 0o600))
	busy, err := ObserveProjectClaim(t.Context(), home, busyPath, testExpansion(t))
	require.NoError(t, err)
	idle, err = ObserveProjectClaim(t.Context(), home, idlePath, testExpansion(t))
	require.NoError(t, err)
	return home, busy, idle
}

func TestWaitingForBusyProjectLeavesOtherProjectsFree(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait func(ctx context.Context, home string, busy *ProjectClaim) error
	}{
		{"project operation", func(ctx context.Context, home string, busy *ProjectClaim) error {
			release, err := AcquireRequiredProjectClaim(ctx, home, busy)
			if err != nil {
				return err
			}
			return release()
		}},
		{"remote exec", func(ctx context.Context, home string, busy *ProjectClaim) error {
			release, err := AcquireRequiredProjectClaimWithTransition(ctx, home, busy)
			if err != nil {
				return err
			}
			return release()
		}},
		{"project registration", func(ctx context.Context, home string, busy *ProjectClaim) error {
			return TransitionProjectRegistration(
				ctx, home, busy.Expansion, busy.Registration.Persisted, func() error { return nil },
			)
		}},
		{"project removal", func(ctx context.Context, home string, busy *ProjectClaim) error {
			fingerprint, err := busy.Registration.Fingerprint()
			if err != nil {
				return err
			}
			_, err = newProjectRemovalService(home, (&projectRemovalProbe{}).probe).RemoveProject(ctx, ProjectRemovalRequest{
				Path: busy.MainPath, ExpectedRepository: busy.Identity,
				ExpectedRegistration: fingerprint, Expansion: busy.Expansion,
			})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				home, busy, idle := twoProjectClaims(t)
				releaseBusy, err := AcquireRequiredProjectClaim(t.Context(), home, busy)
				require.NoError(t, err)
				waiter := make(chan error, 1)
				go func() { waiter <- tc.wait(t.Context(), home, busy) }()
				synctest.Wait()

				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				releaseIdle, err := AcquireRequiredProjectClaim(ctx, home, idle)
				if assert.NoError(t, err, "an idle project must not wait for a busy one") {
					require.NoError(t, releaseIdle())
				}
				select {
				case err := <-waiter:
					t.Errorf("the busy project was entered while in use: %v", err)
				default:
				}

				require.NoError(t, releaseBusy())
				require.NoError(t, <-waiter)
			})
		})
	}
}

func TestWaitNoticeNamesTheBusyProjectOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home, busy, idle := twoProjectClaims(t)
		var notices []string
		ctx := WithWaitNotice(t.Context(), func(waitingFor string) { notices = append(notices, waitingFor) })
		releaseIdle, err := AcquireRequiredProjectClaim(ctx, home, idle)
		require.NoError(t, err)
		require.NoError(t, releaseIdle())
		assert.Empty(t, notices, "a free project needs no notice")

		releaseBusy, err := AcquireRequiredProjectClaim(ctx, home, busy)
		require.NoError(t, err)
		waiter := make(chan error, 1)
		go func() {
			release, err := AcquireRequiredProjectClaim(ctx, home, busy)
			if err == nil {
				err = release()
			}
			waiter <- err
		}()
		time.Sleep(time.Minute)
		synctest.Wait()

		if assert.Len(t, notices, 1) {
			assert.Contains(t, notices[0], busy.MainPath)
		}
		require.NoError(t, releaseBusy())
		require.NoError(t, <-waiter)
	})
}

func TestWaitForProjectListIsAnnounced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home, claim, _ := twoProjectClaims(t)
		transition, err := acquireProjectTransitionFence(t.Context(), home)
		require.NoError(t, err)
		waiting := make(chan string, 1)
		ctx := WithWaitNotice(t.Context(), func(waitingFor string) { waiting <- waitingFor })
		waiter := make(chan error, 1)
		go func() {
			release, err := AcquireRequiredProjectClaim(ctx, home, claim)
			if err == nil {
				err = release()
			}
			waiter <- err
		}()

		assert.Contains(t, <-waiting, "project list")
		require.NoError(t, transition.Unlock())
		require.NoError(t, <-waiter)
	})
}

func TestCanceledWaitForBusyProjectReleasesEveryLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home, busy, idle := twoProjectClaims(t)
		releaseBusy, err := AcquireRequiredProjectClaim(t.Context(), home, busy)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		_, err = AcquireRequiredProjectClaim(ctx, home, busy)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, releaseBusy())
		after, cancelAfter := context.WithTimeout(t.Context(), time.Second)
		defer cancelAfter()
		for _, claim := range []*ProjectClaim{busy, idle} {
			release, err := AcquireRequiredProjectClaim(after, home, claim)
			require.NoError(t, err)
			require.NoError(t, release())
		}
	})
}

func TestContendingProjectClaimsExcludeEachOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home, first, second := twoProjectClaims(t)
		const operations = 4
		done := make(chan error)
		for _, claim := range []*ProjectClaim{first, second} {
			var inUse atomic.Bool
			for range operations {
				go func() {
					release, err := AcquireRequiredProjectClaim(t.Context(), home, claim)
					if err != nil {
						done <- err
						return
					}
					if inUse.Swap(true) {
						err = errors.New("two operations held one project")
					}
					time.Sleep(time.Second)
					inUse.Store(false)
					done <- errors.Join(err, release())
				}()
			}
		}
		for range 2 * operations {
			assert.NoError(t, <-done)
		}
	})
}
