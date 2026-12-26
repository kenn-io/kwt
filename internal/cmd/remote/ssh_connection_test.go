package remote

import (
	"context"
	"strings"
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

func TestSSHLeaseForwardsConnectionIndex(t *testing.T) {
	oldAcquire := acquireSSHLeaseThroughDaemon
	oldJSON, oldIdentity, oldConnection := sshLeaseJSON, sshLeaseRouteIdentity, sshLeaseConnection
	t.Cleanup(func() {
		acquireSSHLeaseThroughDaemon = oldAcquire
		sshLeaseJSON, sshLeaseRouteIdentity, sshLeaseConnection = oldJSON, oldIdentity, oldConnection
	})
	sshLeaseJSON = true
	sshLeaseRouteIdentity = "route-one"
	sshLeaseConnection = 3
	control := &fakeSSHLeaseControl{}
	var requested int
	acquireSSHLeaseThroughDaemon = func(
		_ context.Context,
		request kwt.SSHLeaseRequest,
		_ kwtdaemon.OperationCallbacks,
	) (kwtdaemon.SSHLeaseResult, daemonctl.SSHLeaseControl, error) {
		requested = request.Connection
		return kwtdaemon.SSHLeaseResult{LeaseID: "lease-1"}, control, nil
	}
	command, _, _ := sshResolveTestCommand()
	command.SetIn(strings.NewReader(""))

	require.NoError(t, runSSHLease(command, []string{"build.example.test"}))
	assert.Equal(t, 3, requested)
}
