package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
	kwtdaemon "go.kenn.io/kwt/internal/daemon"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/service"
)

var QueryInventory = queryInventoryForCLI

// requireCoreWorkspaceCapability refuses a daemon that predates Core
// workspace safety while a Core route is configured: it would remove or
// report worktrees without checking their Core terminals.
func requireCoreWorkspaceCapability(observation kwtdaemon.Observation, coreConfigured bool) error {
	if coreConfigured && (observation.Client == nil || !slices.Contains(observation.Status.Capabilities, kwtdaemon.CapabilityCoreWorkspace)) {
		return service.NewError(service.DaemonIncompatible, "the running kwt daemon does not support Core workspace safety; restart it with the current kwt binary", false, nil, nil)
	}
	return nil
}

// coreWorkspaceConfigured reads the machine's Core route once per daemon call.
func coreWorkspaceConfigured() (bool, error) {
	home, err := config.CanonicalHome()
	if err != nil {
		return false, err
	}
	snapshot, err := config.LoadGlobalSnapshotAt(home)
	if err != nil {
		return false, err
	}
	return snapshot.Config.Workspace.CoreSocket != "", nil
}

var RemoveWorktree = removeWorktreeThroughDaemon
var removeWorktreeWithDaemonClient = func(
	ctx context.Context,
	client *kwtdaemon.Client,
	request kwt.RemovalRequest,
) (kwt.RemovalResult, error) {
	return client.RemoveWorktree(ctx, request)
}
var AcquireSSH = func(
	ctx context.Context,
	client *kwtdaemon.Client,
	request kwt.SSHLeaseRequest,
	callbacks kwtdaemon.OperationCallbacks,
) (kwtdaemon.SSHLeaseResult, error) {
	return client.AcquireSSH(ctx, request, callbacks)
}

func ResolveSSH(
	ctx context.Context,
	request kwt.SSHResolveRequest,
) (kwt.SSHRouteSnapshot, error) {
	controller, err := NewController()
	if err != nil {
		return kwt.SSHRouteSnapshot{}, err
	}
	result, err := backoff.Retry(ctx, func() (kwt.SSHRouteSnapshot, error) {
		observation, err := controller.Start(ctx)
		if err != nil {
			return kwt.SSHRouteSnapshot{}, backoff.Permanent(err)
		}
		if err := RequireSSHResolveCapability(observation); err != nil {
			return kwt.SSHRouteSnapshot{}, backoff.Permanent(err)
		}
		result, err := observation.Client.ResolveSSH(ctx, request)
		deadline, draining := inventoryDrainDeadline(err)
		if !draining {
			if err != nil {
				return result, backoff.Permanent(err)
			}
			return result, nil
		}
		return kwt.SSHRouteSnapshot{}, waitInventoryRetry(ctx, deadline)
	}, backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return result, retryErr.LastErr
		}
		return kwt.SSHRouteSnapshot{}, ctx.Err()
	}
	return result, nil
}

func RequireSSHResolveCapability(observation kwtdaemon.Observation) error {
	if observation.Client == nil || !slices.Contains(
		observation.Status.Capabilities,
		kwtdaemon.CapabilitySSHResolve,
	) {
		return service.NewError(
			service.DaemonIncompatible,
			"the running kwt daemon does not provide SSH route resolution",
			false,
			nil,
			nil,
		)
	}
	return nil
}

func requireSSHLifecycleCapabilities(observation kwtdaemon.Observation) error {
	if observation.Client != nil && slices.Contains(
		observation.Status.Capabilities,
		kwtdaemon.CapabilitySSHLifecycle,
	) && slices.Contains(
		observation.Status.Capabilities,
		kwtdaemon.CapabilitySSHLeaseHold,
	) {
		return nil
	}
	return service.NewError(
		service.DaemonIncompatible,
		"the running kwt daemon does not provide current SSH lifecycle management",
		false,
		nil,
		nil,
	)
}

// An older daemon ignores the connection index and would place every lease on
// the shared master, so a caller asking for another master must not proceed.
func requireSSHLeaseConnectionCapability(
	observation kwtdaemon.Observation,
	request kwt.SSHLeaseRequest,
) error {
	if request.Connection == 0 || slices.Contains(
		observation.Status.Capabilities,
		kwtdaemon.CapabilitySSHLeaseConnections,
	) {
		return nil
	}
	return service.NewError(
		service.DaemonIncompatible,
		"the running kwt daemon does not support additional SSH connections",
		false,
		nil,
		nil,
	)
}

type SSHLeaseControl interface {
	Touch(context.Context, string) error
	Hold(context.Context, string) (io.ReadCloser, error)
	Release(context.Context, string) error
}

type daemonSSHLeaseControl struct{ client *kwtdaemon.Client }

func (c daemonSSHLeaseControl) Touch(ctx context.Context, leaseID string) error {
	return c.client.TouchSSHLease(ctx, leaseID)
}

func (c daemonSSHLeaseControl) Hold(ctx context.Context, leaseID string) (io.ReadCloser, error) {
	return c.client.HoldSSHLease(ctx, leaseID)
}

func (c daemonSSHLeaseControl) Release(ctx context.Context, leaseID string) error {
	return c.client.ReleaseSSHLease(ctx, leaseID)
}

func AcquireSSHLease(
	ctx context.Context,
	request kwt.SSHLeaseRequest,
	callbacks kwtdaemon.OperationCallbacks,
) (kwtdaemon.SSHLeaseResult, SSHLeaseControl, error) {
	controller, err := NewController()
	if err != nil {
		return kwtdaemon.SSHLeaseResult{}, nil, err
	}
	var control SSHLeaseControl
	result, err := backoff.Retry(ctx, func() (kwtdaemon.SSHLeaseResult, error) {
		observation, err := controller.Start(ctx)
		if err != nil {
			return kwtdaemon.SSHLeaseResult{}, backoff.Permanent(err)
		}
		if err := requireSSHLifecycleCapabilities(observation); err != nil {
			return kwtdaemon.SSHLeaseResult{}, backoff.Permanent(err)
		}
		if err := requireSSHLeaseConnectionCapability(observation, request); err != nil {
			return kwtdaemon.SSHLeaseResult{}, backoff.Permanent(err)
		}
		var exposed atomic.Bool
		trackedCallbacks := kwtdaemon.OperationCallbacks{
			Event: func(event service.OperationEvent) error {
				exposed.Store(true)
				if callbacks.Event == nil {
					return nil
				}
				return callbacks.Event(event)
			},
		}
		if callbacks.Prompt != nil {
			trackedCallbacks.Prompt = func(
				promptContext context.Context,
				prompt service.OperationPrompt,
			) (string, error) {
				exposed.Store(true)
				return callbacks.Prompt(promptContext, prompt)
			}
		}
		result, acquireErr := AcquireSSH(
			ctx, observation.Client, request, trackedCallbacks,
		)
		deadline, draining := inventoryDrainDeadline(acquireErr)
		if !draining {
			if acquireErr != nil {
				if result.LeaseID == "" {
					return result, backoff.Permanent(acquireErr)
				}
				control = daemonSSHLeaseControl{client: observation.Client}
				return result, backoff.Permanent(acquireErr)
			}
			control = daemonSSHLeaseControl{client: observation.Client}
			return result, nil
		}
		if exposed.Load() {
			if result.LeaseID == "" {
				return result, backoff.Permanent(acquireErr)
			}
			control = daemonSSHLeaseControl{client: observation.Client}
			return result, backoff.Permanent(acquireErr)
		}
		return kwtdaemon.SSHLeaseResult{}, waitInventoryRetry(ctx, deadline)
	}, backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return result, control, retryErr.LastErr
		}
		return kwtdaemon.SSHLeaseResult{}, nil, ctx.Err()
	}
	return result, control, nil
}

func RemoveProject(
	ctx context.Context,
	request kwt.ProjectRemovalRequest,
) (kwt.ProjectRemovalResult, error) {
	controller, err := NewController()
	if err != nil {
		return kwt.ProjectRemovalResult{}, err
	}
	coreConfigured, err := coreWorkspaceConfigured()
	if err != nil {
		return kwt.ProjectRemovalResult{}, err
	}
	result, err := backoff.Retry(ctx, func() (kwt.ProjectRemovalResult, error) {
		observation, err := controller.Start(ctx)
		if err != nil {
			return kwt.ProjectRemovalResult{}, backoff.Permanent(err)
		}
		if observation.Client == nil || !slices.Contains(
			observation.Status.Capabilities,
			kwtdaemon.CapabilityProjectRemoval,
		) {
			return kwt.ProjectRemovalResult{}, backoff.Permanent(service.NewError(
				service.DaemonIncompatible,
				"the running kwt daemon does not provide project removal",
				false, nil, nil,
			))
		}
		if err := requireCoreWorkspaceCapability(observation, coreConfigured); err != nil {
			return kwt.ProjectRemovalResult{}, backoff.Permanent(err)
		}
		result, err := observation.Client.RemoveProject(ctx, request)
		deadline, draining := inventoryDrainDeadline(err)
		if !draining {
			if err != nil {
				return result, backoff.Permanent(err)
			}
			return result, nil
		}
		return kwt.ProjectRemovalResult{}, waitInventoryRetry(ctx, deadline)
	}, backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return result, retryErr.LastErr
		}
		return kwt.ProjectRemovalResult{}, ctx.Err()
	}
	return result, nil
}

func MutationRequiresRefresh(err error) bool {
	return kwtdaemon.RequiresRefresh(err)
}

func removeWorktreeThroughDaemon(
	ctx context.Context,
	request kwt.RemovalRequest,
) (kwt.RemovalResult, error) {
	controller, err := NewController()
	if err != nil {
		return kwt.RemovalResult{}, err
	}
	coreConfigured, err := coreWorkspaceConfigured()
	if err != nil {
		return kwt.RemovalResult{}, err
	}
	result, err := backoff.Retry(ctx, func() (kwt.RemovalResult, error) {
		observation, err := controller.Start(ctx)
		if err != nil {
			return kwt.RemovalResult{}, backoff.Permanent(err)
		}
		requiredCapability := kwtdaemon.CapabilityRemoval
		if request.Session != nil || request.ExpectedBranch != "" || request.ExpectedHead != "" {
			requiredCapability = kwtdaemon.CapabilityGuardedRemoval
		}
		if observation.Client == nil ||
			!slices.Contains(observation.Status.Capabilities, requiredCapability) {
			return kwt.RemovalResult{}, backoff.Permanent(service.NewError(
				service.DaemonIncompatible,
				"the running kwt daemon does not provide the required worktree removal contract",
				false,
				nil,
				nil,
			))
		}
		if err := requireCoreWorkspaceCapability(observation, coreConfigured); err != nil {
			return kwt.RemovalResult{}, backoff.Permanent(err)
		}
		result, err := removeWorktreeWithDaemonClient(ctx, observation.Client, request)
		deadline, draining := inventoryDrainDeadline(err)
		if !draining {
			if err != nil {
				return result, backoff.Permanent(err)
			}
			return result, nil
		}
		return kwt.RemovalResult{}, waitInventoryRetry(ctx, deadline)
	}, backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return result, retryErr.LastErr
		}
		return kwt.RemovalResult{}, ctx.Err()
	}
	return result, nil
}

func queryInventoryForCLI(
	ctx context.Context,
	request kwt.Request,
	interactive bool,
	stderr io.Writer,
) (kwt.Result, error) {
	return queryInventoryForCLIWithRequirement(
		ctx,
		request,
		interactive,
		stderr,
		requireInventoryCapability,
	)
}

func QueryInspectionInventory(
	ctx context.Context,
	request kwt.Request,
	interactive bool,
	stderr io.Writer,
) (kwt.Result, error) {
	return queryInventoryForCLIWithRequirement(
		ctx,
		request,
		interactive,
		stderr,
		requireInspectionInventoryCapability,
	)
}

func queryInventoryForCLIWithRequirement(
	ctx context.Context,
	request kwt.Request,
	interactive bool,
	stderr io.Writer,
	requireCapability func(kwtdaemon.Observation) error,
) (kwt.Result, error) {
	controller, err := NewController()
	if err != nil {
		return kwt.Result{}, err
	}
	if interactive {
		request.UntrustedConfig = kwt.RequireConfigInteraction
	} else {
		request.UntrustedConfig = kwt.IgnoreUntrustedConfig
	}
	declined := false
	for {
		result, queryErr := queryDaemonInventory(
			ctx,
			controller,
			request,
			requireCapability,
		)
		if queryErr == nil {
			writeConfigNotes(stderr, result.Notes, interactive, declined)
			return result, nil
		}
		if !interactive || !service.IsCode(queryErr, service.InteractionRequired) {
			return kwt.Result{}, queryErr
		}
		requirement, requirementErr := trustRequirement(queryErr)
		if requirementErr != nil {
			return kwt.Result{}, requirementErr
		}
		approved, promptErr := config.PromptTrustRequirement(requirement)
		if promptErr != nil {
			return kwt.Result{}, promptErr
		}
		if !approved {
			declined = true
			request.UntrustedConfig = kwt.IgnoreUntrustedConfig
			continue
		}
		observation, startErr := controller.Start(ctx)
		if startErr != nil {
			return kwt.Result{}, startErr
		}
		if err := requireCapability(observation); err != nil {
			return kwt.Result{}, err
		}
		if err := observation.Client.ApproveConfig(ctx, kwt.ConfigApproval{
			Path: requirement.Path, Digest: requirement.Digest,
		}); err != nil {
			return kwt.Result{}, err
		}
		request.UntrustedConfig = kwt.RequireConfigInteraction
	}
}

func queryDaemonInventory(
	ctx context.Context,
	controller Controller,
	request kwt.Request,
	requireCapability func(kwtdaemon.Observation) error,
) (kwt.Result, error) {
	coreConfigured, err := coreWorkspaceConfigured()
	if err != nil {
		return kwt.Result{}, err
	}
	result, err := backoff.Retry(ctx, func() (kwt.Result, error) {
		observation, err := controller.Start(ctx)
		if err != nil {
			return kwt.Result{}, backoff.Permanent(err)
		}
		if err := requireCapability(observation); err != nil {
			return kwt.Result{}, backoff.Permanent(err)
		}
		if err := requireCoreWorkspaceCapability(observation, coreConfigured); err != nil {
			return kwt.Result{}, backoff.Permanent(err)
		}
		result, err := observation.Client.Inventory(ctx, request)
		deadline, draining := inventoryDrainDeadline(err)
		if !draining {
			if err != nil {
				return result, backoff.Permanent(err)
			}
			return result, nil
		}
		return kwt.Result{}, waitInventoryRetry(ctx, deadline)
	}, backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return result, retryErr.LastErr
		}
		return kwt.Result{}, ctx.Err()
	}
	return result, nil
}

func inventoryDrainDeadline(err error) (*time.Time, bool) {
	var typed *service.Error
	if !errors.As(err, &typed) ||
		(typed.Code != service.DaemonDraining && typed.Code != service.Busy) {
		return nil, false
	}
	switch deadline := typed.Details["drain_deadline"].(type) {
	case time.Time:
		return &deadline, true
	case *time.Time:
		return deadline, deadline != nil
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, deadline)
		return &parsed, err == nil
	default:
		return nil, false
	}
}

func requireInventoryCapability(observation kwtdaemon.Observation) error {
	if observation.Client == nil || !slices.Contains(observation.Status.Capabilities, kwtdaemon.CapabilityInventory) {
		build := cli.CurrentBuildInfo()
		invoking := kwtdaemon.Build{
			Version: build.Version, Revision: build.Revision, RevisionTime: build.RevisionTime,
		}
		running := kwtdaemon.Build{
			Version: observation.Status.Version, Revision: observation.Status.Revision,
			RevisionTime: observation.Status.RevisionTime,
		}
		_, advertisedTime := observation.Record.Metadata["revision_time"]
		if kwtdaemon.CompareBuilds(invoking, running, advertisedTime) == kwtdaemon.BuildOlder {
			clientLabel, daemonLabel := invoking.Version, running.Version
			if invoking.RevisionTime != "" {
				clientLabel += ", " + invoking.RevisionTime
			}
			if running.RevisionTime != "" {
				daemonLabel += ", " + running.RevisionTime
			}
			return service.NewError(
				service.ClientOutdated,
				fmt.Sprintf(
					"this kwt (%s) is older than the running daemon (%s); upgrade the CLI or run the daemon's own binary",
					clientLabel, daemonLabel,
				),
				false, nil, nil,
			)
		}
		return service.NewError(
			service.DaemonIncompatible,
			"the running kwt daemon does not provide the worktree inventory contract required by this CLI",
			false,
			nil,
			nil,
		)
	}
	return nil
}

func requireInspectionInventoryCapability(
	observation kwtdaemon.Observation,
) error {
	if err := requireInventoryCapability(observation); err != nil {
		return err
	}
	if !slices.Contains(
		observation.Status.Capabilities,
		kwtdaemon.CapabilityInventoryConfig,
	) {
		return service.NewError(
			service.DaemonIncompatible,
			"the running kwt daemon does not provide config-bearing worktree inventory",
			false,
			nil,
			nil,
		)
	}
	return nil
}

// waitInventoryRetry describes the next drain wait to the enclosing Retry call.
func waitInventoryRetry(ctx context.Context, deadline *time.Time) error {
	delay := 50 * time.Millisecond
	if deadline != nil {
		remaining := time.Until(*deadline)
		if remaining <= 0 {
			return backoff.Permanent(service.NewError(
				service.DaemonDraining,
				"the kwt daemon is still draining",
				true,
				map[string]any{"drain_deadline": deadline.Format(time.RFC3339Nano)},
				nil,
			))
		}
		if remaining < delay {
			delay = remaining
		}
	}
	if err := ctx.Err(); err != nil {
		return backoff.Permanent(err)
	}
	return backoff.RetryAfter(delay, nil)
}

func trustRequirement(err error) (config.TrustRequiredError, error) {
	var typed *service.Error
	if !errors.As(err, &typed) {
		return config.TrustRequiredError{}, err
	}
	requirement := config.TrustRequiredError{
		Path:      detailString(typed.Details, "path"),
		Digest:    detailString(typed.Details, "digest"),
		Preview:   detailString(typed.Details, "preview"),
		Size:      detailInt(typed.Details, "size"),
		Truncated: detailBool(typed.Details, "truncated"),
	}
	if detailString(typed.Details, "kind") != "repository_config_trust" ||
		requirement.Path == "" || requirement.Digest == "" {
		return config.TrustRequiredError{}, service.NewError(
			service.DaemonTransportFailed,
			"kwt daemon returned an incomplete trust requirement",
			false,
			nil,
			err,
		)
	}
	return requirement, nil
}

func detailString(details map[string]any, key string) string {
	value, _ := details[key].(string)
	return value
}

func detailBool(details map[string]any, key string) bool {
	value, _ := details[key].(bool)
	return value
}

func detailInt(details map[string]any, key string) int {
	switch value := details[key].(type) {
	case int:
		return value
	case float64:
		return int(value)
	default:
		return 0
	}
}

func writeConfigNotes(stderr io.Writer, notes []kwt.Note, interactive, declined bool) {
	coreMessages := make(map[string]bool)
	for _, note := range notes {
		if note.Code == "core_endpoint_degraded" {
			// An unreachable Core repeats the same message for every workspace.
			if !coreMessages[note.Message] {
				coreMessages[note.Message] = true
				_, _ = fmt.Fprintf(stderr, "kwt: Herdr Core lookup degraded: %s\n", note.Message)
			}
			continue
		}
		if note.Code == "tmux_lookup_degraded" {
			_, _ = fmt.Fprintf(stderr, "kwt: tmux lookup degraded: %s\n", utils.Printable(note.Message))
			continue
		}
		if note.Code == "tmux_endpoint_degraded" {
			_, _ = fmt.Fprintf(
				stderr,
				"kwt: could not verify tmux endpoint for %s: %s (using the dedicated kwt server)\n",
				utils.Printable(note.Path),
				utils.Printable(note.Message),
			)
			continue
		}
		if note.Code == "trust_store_unavailable" {
			_, _ = fmt.Fprintf(
				stderr,
				"kwt: failed to load trust store %s (continuing empty)\n",
				utils.Printable(note.Path),
			)
			continue
		}
		if note.Code == "unsafe_config_skipped" {
			_, _ = fmt.Fprintf(stderr, "kwt: skipping unsafe local config %s\n", utils.Printable(note.Path))
			continue
		}
		if note.Code != "untrusted_config_skipped" {
			continue
		}
		if interactive && declined {
			_, _ = fmt.Fprintf(stderr, "kwt: local config %s not trusted, skipping\n", utils.Printable(note.Path))
			continue
		}
		_, _ = fmt.Fprintf(stderr, "kwt: %s\n", config.UntrustedConfigNotice(note.Path))
	}
}
