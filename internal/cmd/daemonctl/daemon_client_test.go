package daemonctl

import (
	"context"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	kwtdaemon "go.kenn.io/kwt/internal/daemon"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/service"
)

func TestCoreWorkspaceCapabilityRejectsOlderDaemon(t *testing.T) {
	observation := kwtdaemon.Observation{Client: &kwtdaemon.Client{}}
	assert.True(t, service.IsCode(requireCoreWorkspaceCapability(observation, true), service.DaemonIncompatible))
	observation.Status.Capabilities = []string{kwtdaemon.CapabilityCoreWorkspace}
	assert.NoError(t, requireCoreWorkspaceCapability(observation, true))
	assert.NoError(t, requireCoreWorkspaceCapability(kwtdaemon.Observation{}, false))
}

func TestAcquireSSHLeaseDoesNotRetryDrainAfterExposingOperation(t *testing.T) {
	for _, kind := range []service.OperationEventKind{
		service.OperationEventProgress,
		service.OperationEventPrompt,
	} {
		t.Run(string(kind), func(t *testing.T) {
			oldFactory := NewController
			oldAcquire := AcquireSSH
			t.Cleanup(func() {
				NewController = oldFactory
				AcquireSSH = oldAcquire
			})
			NewController = func() (Controller, error) {
				return &cmdtest.FakeController{Observation: kwtdaemon.Observation{
					State:  kwtdaemon.RuntimeReady,
					Client: &kwtdaemon.Client{},
					Status: kwtdaemon.Status{Capabilities: []string{
						kwtdaemon.CapabilitySSHLeaseHold,
						kwtdaemon.CapabilitySSHLifecycle,
					}},
				}}, nil
			}
			attempts := 0
			AcquireSSH = func(
				ctx context.Context,
				_ *kwtdaemon.Client,
				_ kwt.SSHLeaseRequest,
				callbacks kwtdaemon.OperationCallbacks,
			) (kwtdaemon.SSHLeaseResult, error) {
				attempts++
				if attempts > 1 {
					return kwtdaemon.SSHLeaseResult{LeaseID: "duplicate"}, nil
				}
				event := service.OperationEvent{Kind: kind}
				if kind == service.OperationEventPrompt {
					event.Prompt = &service.OperationPrompt{ID: "prompt-1", Message: "Password:"}
				}
				require.NoError(t, callbacks.Event(event))
				if event.Prompt != nil {
					_, err := callbacks.Prompt(ctx, *event.Prompt)
					require.NoError(t, err)
				}
				return kwtdaemon.SSHLeaseResult{}, service.NewError(
					service.DaemonDraining,
					"daemon is draining",
					true,
					map[string]any{"drain_deadline": time.Now().Add(5 * time.Millisecond)},
					nil,
				)
			}
			events := 0
			prompts := 0
			_, _, err := AcquireSSHLease(
				t.Context(),
				kwt.SSHLeaseRequest{},
				kwtdaemon.OperationCallbacks{
					Event: func(service.OperationEvent) error {
						events++
						return nil
					},
					Prompt: func(context.Context, service.OperationPrompt) (string, error) {
						prompts++
						return "secret", nil
					},
				},
			)
			require.Error(t, err)
			assert.True(t, service.IsCode(err, service.DaemonDraining), err)
			assert.Equal(t, 1, attempts)
			assert.Equal(t, 1, events)
			if kind == service.OperationEventPrompt {
				assert.Equal(t, 1, prompts)
			} else {
				assert.Equal(t, 0, prompts)
			}
		})
	}
}

func TestRequireSSHLifecycleCapabilitiesRejectsDaemonWithoutLeaseHold(t *testing.T) {
	err := requireSSHLifecycleCapabilities(kwtdaemon.Observation{
		Client: &kwtdaemon.Client{},
		Status: kwtdaemon.Status{Capabilities: []string{
			kwtdaemon.CapabilitySSHLifecycle,
		}},
	})
	require.Error(t, err)
	assert.True(t, service.IsCode(err, service.DaemonIncompatible))
}

func TestInventoryDrainDeadlineRequiresDaemonDrainingCode(t *testing.T) {
	deadline := time.Now().UTC().Add(time.Minute)
	tests := []struct {
		name string
		err  error
		want *time.Time
	}{
		{
			name: "inventory refresh timeout",
			err:  service.NewError(service.InventoryTimeout, "inventory refresh timed out", true, nil, nil),
		},
		{
			name: "daemon drain",
			err: service.NewError(service.DaemonDraining, "daemon is draining", true, map[string]any{
				"drain_deadline": deadline.Format(time.RFC3339Nano),
			}, nil),
			want: &deadline,
		},
		{
			name: "legacy daemon drain",
			err: service.NewError(service.Busy, "daemon is draining", true, map[string]any{
				"drain_deadline": deadline,
			}, nil),
			want: &deadline,
		},
		{
			name: "legacy busy without deadline",
			err:  service.NewError(service.Busy, "inventory is busy", true, nil, nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := inventoryDrainDeadline(tt.err)
			if tt.want == nil {
				assert.False(t, ok)
				assert.Nil(t, got)
				return
			}
			require.True(t, ok)
			require.NotNil(t, got)
			assert.Equal(t, *tt.want, *got)
		})
	}
}

func TestTrustRequirementDecodesHTTPDetailTypes(t *testing.T) {
	err := service.NewError(service.InteractionRequired, "trust", false, map[string]any{
		"kind": "repository_config_trust", "path": "/repo/.kwt.toml",
		"digest": "abc", "size": float64(42), "preview": "[naming]", "truncated": true,
	}, nil)
	requirement, decodeErr := trustRequirement(err)
	require.NoError(t, decodeErr)
	assert.Equal(t, 42, requirement.Size)
	assert.True(t, requirement.Truncated)
}

func TestConditionalRemovalRejectsVersionOneDaemonBeforeMutation(t *testing.T) {
	oldFactory := NewController
	oldRemove := removeWorktreeWithDaemonClient
	t.Cleanup(func() {
		NewController = oldFactory
		removeWorktreeWithDaemonClient = oldRemove
	})

	NewController = func() (Controller, error) {
		return &cmdtest.FakeController{Observation: kwtdaemon.Observation{
			State: kwtdaemon.RuntimeReady,
			Status: kwtdaemon.Status{
				Capabilities: []string{kwtdaemon.CapabilityRemoval},
			},
			Client: &kwtdaemon.Client{},
		}}, nil
	}
	mutated := false
	removeWorktreeWithDaemonClient = func(
		context.Context,
		*kwtdaemon.Client,
		kwt.RemovalRequest,
	) (kwt.RemovalResult, error) {
		mutated = true
		return kwt.RemovalResult{}, nil
	}

	requests := map[string]kwt.RemovalRequest{
		"session condition":  {Session: &tmux.RemovalSessionCondition{}},
		"checkout condition": {ExpectedBranch: "topic", ExpectedHead: "abc123"},
	}
	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			mutated = false
			_, err := removeWorktreeThroughDaemon(t.Context(), request)

			require.Error(t, err)
			assert.True(t, service.IsCode(err, service.DaemonIncompatible))
			assert.False(t, mutated, "an older daemon must be rejected before removal is dispatched")
		})
	}
}

func TestInventoryCapabilityMismatchReportsBuildOrder(t *testing.T) {
	oldVersion, oldCommit, oldTime, oldRead := cli.Version, cli.Commit, cli.RevisionTime, cli.ReadBuildInfo
	t.Cleanup(func() {
		cli.Version, cli.Commit, cli.RevisionTime, cli.ReadBuildInfo = oldVersion, oldCommit, oldTime, oldRead
	})
	cli.Version, cli.Commit, cli.RevisionTime = "sha-client", "client-revision", "2026-08-01T12:00:00Z"
	cli.ReadBuildInfo = func() (*debug.BuildInfo, bool) { return nil, false }

	for _, test := range []struct {
		name         string
		daemonTime   string
		capabilities []string
		code         service.Code
		message      string
	}{
		{
			name: "newer daemon", daemonTime: "2026-09-01T12:00:00Z",
			capabilities: []string{"worktree.inventory.v3"},
			code:         service.ClientOutdated, message: "upgrade the CLI or run the daemon's own binary",
		},
		{
			name: "older daemon", daemonTime: "2026-07-01T12:00:00Z",
			code:    service.DaemonIncompatible,
			message: "does not provide the worktree inventory contract required by this CLI",
		},
		{
			name: "unknown order", daemonTime: "",
			code:    service.DaemonIncompatible,
			message: "does not provide the worktree inventory contract required by this CLI",
		},
		{
			name: "equal time", daemonTime: cli.RevisionTime,
			code:    service.DaemonIncompatible,
			message: "does not provide the worktree inventory contract required by this CLI",
		},
		{
			name: "compatible newer daemon", daemonTime: "2026-09-01T12:00:00Z",
			capabilities: []string{kwtdaemon.CapabilityInventory},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := kwtdaemon.Observation{
				Client: &kwtdaemon.Client{},
				Status: kwtdaemon.Status{
					Version: "sha-daemon", Revision: "daemon-revision",
					RevisionTime: test.daemonTime, Capabilities: test.capabilities,
				},
			}
			observation.Record.Metadata = map[string]string{"revision_time": test.daemonTime}
			err := requireInventoryCapability(observation)
			if test.code == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, service.IsCode(err, test.code), "%v", err)
			assert.Contains(t, err.Error(), test.message)
			assert.False(t, service.AsError(err).Retryable)
			if test.code == service.ClientOutdated {
				assert.Contains(t, err.Error(), cli.Version)
				assert.Contains(t, err.Error(), cli.RevisionTime)
				assert.Contains(t, err.Error(), "sha-daemon")
				assert.Contains(t, err.Error(), test.daemonTime)
			}
		})
	}
}
