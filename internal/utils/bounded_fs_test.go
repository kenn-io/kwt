package utils

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPathProbeTrackerTimesOutStallsAncestorsAndRecovers(t *testing.T) {
	deadRoot := filepath.Join(t.TempDir(), "dead-share")
	childPath := filepath.Join(deadRoot, ".kwt.toml")

	synctest.Test(t, func(t *testing.T) {
		tracker := NewPathProbeTracker(4, 8, DefaultPathProbeTimeout)
		release := make(chan struct{})
		var calls atomic.Int32

		start := time.Now()
		_, err := runPathProbeOnTracker(tracker, t.Context(), deadRoot, "stat", func() (string, error) {
			calls.Add(1)
			<-release
			return "ok", nil
		})
		require.ErrorIs(t, err, ErrPathProbeTimeout)
		assert.Equal(t, DefaultPathProbeTimeout, time.Since(start))
		assert.True(t, tracker.IsStalled(deadRoot))
		assert.True(t, tracker.IsStalled(childPath))

		// Subsequent probes on the stalled path and its children fail immediately
		// without invoking the filesystem callback again.
		fastStart := time.Now()
		_, err = runPathProbeOnTracker(tracker, t.Context(), deadRoot, "eval-symlinks", func() (string, error) {
			calls.Add(1)
			return "should-not-run", nil
		})
		require.ErrorIs(t, err, ErrPathProbeTimeout)
		assert.Zero(t, time.Since(fastStart))

		_, err = runPathProbeOnTracker(tracker, t.Context(), childPath, "config-trust", func() (string, error) {
			calls.Add(1)
			return "should-not-run", nil
		})
		require.ErrorIs(t, err, ErrPathProbeTimeout)
		assert.Equal(t, int32(1), calls.Load())

		// Unblocking the stalled call clears the stalled mark automatically.
		close(release)
		synctest.Wait()
		assert.False(t, tracker.IsStalled(deadRoot))
		assert.False(t, tracker.IsStalled(childPath))

		got, err := runPathProbeOnTracker(tracker, t.Context(), deadRoot, "stat", func() (string, error) {
			calls.Add(1)
			return "recovered", nil
		})
		require.NoError(t, err)
		assert.Equal(t, "recovered", got)
		assert.Equal(t, int32(2), calls.Load())
	})
}

func TestPathProbeTrackerCallerCancelDoesNotMarkHealthyPathStalled(t *testing.T) {
	target := filepath.Join(t.TempDir(), "slow-but-healthy")

	synctest.Test(t, func(t *testing.T) {
		tracker := NewPathProbeTracker(4, 8, DefaultPathProbeTimeout)
		release := make(chan struct{})

		shortCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		_, err := runPathProbeOnTracker(tracker, shortCtx, target, "stat", func() (string, error) {
			<-release
			return "ok", nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.False(t, tracker.IsStalled(target), "caller cancellation before probe timeout must not mark path stalled")

		close(release)
		synctest.Wait()
		assert.False(t, tracker.IsStalled(target))
	})
}
