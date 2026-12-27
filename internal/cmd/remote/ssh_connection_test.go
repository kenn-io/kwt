package remote

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	kwtdaemon "go.kenn.io/kwt/internal/daemon"
	"go.kenn.io/kwt/service"
)

func TestAcquireSSHLeaseRequiresConnectionCapabilityForExtraMasters(t *testing.T) {
	oldFactory := daemonctl.NewController
	oldAcquire := daemonctl.AcquireSSH
	t.Cleanup(func() {
		daemonctl.NewController = oldFactory
		daemonctl.AcquireSSH = oldAcquire
	})
	lifecycleOnly := []string{
		kwtdaemon.CapabilitySSHLeaseHold,
		kwtdaemon.CapabilitySSHLifecycle,
	}
	var forwarded []int
	daemonctl.AcquireSSH = func(
		_ context.Context,
		_ *kwtdaemon.Client,
		request kwt.SSHLeaseRequest,
		_ kwtdaemon.OperationCallbacks,
	) (kwtdaemon.SSHLeaseResult, error) {
		forwarded = append(forwarded, request.Connection)
		return kwtdaemon.SSHLeaseResult{LeaseID: "lease"}, nil
	}
	useCapabilities := func(capabilities []string) {
		daemonctl.NewController = func() (daemonctl.Controller, error) {
			return &cmdtest.FakeController{Observation: kwtdaemon.Observation{
				State:  kwtdaemon.RuntimeReady,
				Client: &kwtdaemon.Client{},
				Status: kwtdaemon.Status{Capabilities: capabilities},
			}}, nil
		}
	}

	useCapabilities(lifecycleOnly)
	_, _, err := daemonctl.AcquireSSHLease(
		t.Context(), kwt.SSHLeaseRequest{}, kwtdaemon.OperationCallbacks{},
	)
	require.NoError(t, err, "the shared master works on an older daemon")
	_, _, err = daemonctl.AcquireSSHLease(
		t.Context(), kwt.SSHLeaseRequest{Connection: 1}, kwtdaemon.OperationCallbacks{},
	)
	assert.True(t, service.IsCode(err, service.DaemonIncompatible), err)

	useCapabilities(append(lifecycleOnly, kwtdaemon.CapabilitySSHLeaseConnections))
	_, _, err = daemonctl.AcquireSSHLease(
		t.Context(), kwt.SSHLeaseRequest{Connection: 1}, kwtdaemon.OperationCallbacks{},
	)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1}, forwarded)
}
