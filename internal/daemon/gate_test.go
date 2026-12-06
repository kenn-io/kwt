package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/service"
)

func TestGateRejectsNewWorkDuringDrainWithDeadline(t *testing.T) {
	now := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	gate := NewGate(now)
	deadline := now.Add(5 * time.Minute)
	gate.BeginDrain(deadline)

	_, err := gate.Reserve(ReservationWork, now)
	var typed *service.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, service.DaemonDraining, typed.Code)
	assert.True(t, typed.Retryable)
	assert.Equal(t, deadline, typed.Details["drain_deadline"])
}

func TestGateWaitsForReservationsOrDrainDeadline(t *testing.T) {
	now := time.Now()
	gate := NewGate(now)
	release, err := gate.Reserve(ReservationLease, now)
	require.NoError(t, err)
	gate.BeginDrain(now.Add(time.Minute))

	result := make(chan DrainResult, 1)
	go func() { result <- gate.WaitForDrain(t.Context(), now) }()
	select {
	case <-result:
		require.FailNow(t, "drain completed while a lease was active")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	assert.Equal(t, DrainReleased, <-result)
}

func TestGateDeadlineInvalidatesReservations(t *testing.T) {
	now := time.Now()
	gate := NewGate(now)
	_, err := gate.Reserve(ReservationLease, now)
	require.NoError(t, err)
	gate.BeginDrain(now.Add(-time.Millisecond))
	assert.Equal(t, DrainDeadline, gate.WaitForDrain(t.Context(), now))
}

func TestGateWaitForReleaseContinuesAfterDrainDeadline(t *testing.T) {
	now := time.Now()
	gate := NewGate(now)
	release, err := gate.Reserve(ReservationWork, now)
	require.NoError(t, err)
	gate.BeginDrain(now.Add(-time.Millisecond))
	assert.Equal(t, DrainDeadline, gate.WaitForDrain(t.Context(), now))

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result := make(chan bool, 1)
	go func() { result <- gate.WaitForRelease(ctx) }()
	select {
	case <-result:
		t.Fatal("cleanup wait returned while work remained active")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	assert.True(t, <-result)
}

func TestGateIdleDecisionIgnoresHealthAndWarmResources(t *testing.T) {
	now := time.Now()
	gate := NewGate(now)
	gate.Touch(now)
	assert.False(t, gate.ShouldStopForIdle(now.Add(time.Hour), 2*time.Hour))
	assert.True(t, gate.ShouldStopForIdle(now.Add(2*time.Hour), 2*time.Hour))
	assert.False(t, gate.ShouldStopForIdle(now.Add(24*time.Hour), 0))
}

func TestGateTracksOldestActiveWorkReservation(t *testing.T) {
	base := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	gate := NewGate(base)
	assert.True(t, gate.Snapshot().OldestWorkStartedAt.IsZero())

	releaseLease, err := gate.Reserve(ReservationLease, base.Add(time.Second))
	require.NoError(t, err)
	defer releaseLease()
	assert.True(t, gate.Snapshot().OldestWorkStartedAt.IsZero())

	firstStart := base.Add(10 * time.Second)
	releaseFirst, err := gate.Reserve(ReservationWork, firstStart)
	require.NoError(t, err)
	secondStart := base.Add(25 * time.Second)
	releaseSecond, err := gate.Reserve(ReservationWork, secondStart)
	require.NoError(t, err)

	snapshot := gate.Snapshot()
	assert.Equal(t, 2, snapshot.ActiveWork)
	assert.Equal(t, firstStart, snapshot.OldestWorkStartedAt)

	releaseFirst()
	snapshot = gate.Snapshot()
	assert.Equal(t, 1, snapshot.ActiveWork)
	assert.Equal(t, secondStart, snapshot.OldestWorkStartedAt)

	releaseSecond()
	snapshot = gate.Snapshot()
	assert.Equal(t, 0, snapshot.ActiveWork)
	assert.True(t, snapshot.OldestWorkStartedAt.IsZero())
}
