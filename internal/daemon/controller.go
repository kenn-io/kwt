package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	"golang.org/x/mod/semver"
)

type replacementDecision uint8

const (
	reuseDaemon replacementDecision = iota
	replaceDaemon
)

type ControllerOptions struct {
	Home             string
	Build            Build
	Config           models.DaemonConfig
	Executable       string
	Environment      []string
	Progress         io.Writer
	AllowEphemeral   bool
	Inspect          func(context.Context) (Observation, error)
	Launch           func(context.Context) error
	RequestShutdown  func(context.Context, Observation, string) (Status, error)
	PollInterval     time.Duration
	StartTimeout     time.Duration
	CleanupAllowance time.Duration
}

type Controller struct {
	options ControllerOptions
}

func NewController(options ControllerOptions) *Controller {
	if options.Progress == nil {
		options.Progress = io.Discard
	}
	if options.Environment == nil {
		options.Environment = os.Environ()
	}
	if options.PollInterval <= 0 {
		options.PollInterval = 50 * time.Millisecond
	}
	if options.StartTimeout <= 0 {
		options.StartTimeout = 10 * time.Second
	}
	if options.CleanupAllowance <= 0 {
		options.CleanupAllowance = 5 * time.Second
	}
	controller := &Controller{options: options}
	if controller.options.Inspect == nil {
		controller.options.Inspect = func(ctx context.Context) (Observation, error) {
			return Inspect(ctx, RuntimeStore(controller.options.Home), controller.options.Home)
		}
	}
	if controller.options.RequestShutdown == nil {
		controller.options.RequestShutdown = requestShutdown
	}
	return controller
}

func (c *Controller) Status(ctx context.Context) (Observation, error) {
	return c.options.Inspect(ctx)
}

func (c *Controller) Start(ctx context.Context) (Observation, error) {
	release, err := RuntimeStore(c.options.Home).AcquireStartLock(ctx)
	if err != nil {
		return Observation{}, err
	}
	defer release()
	return c.startLocked(ctx)
}

func (c *Controller) Stop(ctx context.Context) error {
	release, err := RuntimeStore(c.options.Home).AcquireStartLock(ctx)
	if err != nil {
		return err
	}
	defer release()

	observation, err := c.options.Inspect(ctx)
	if err != nil {
		return err
	}
	switch observation.State {
	case RuntimeAbsent:
		return nil
	case RuntimeReady, RuntimeStarting, RuntimeFailed:
		status, err := c.options.RequestShutdown(ctx, observation, "stop")
		if err != nil {
			return err
		}
		c.reportShutdown(status)
	case RuntimeDraining:
		c.reportDrain(observation)
	case RuntimeIncompatible:
		return c.incompatibleError(observation)
	case RuntimeUnresponsive:
		return c.unresponsiveError(observation)
	}
	return c.waitForAbsent(ctx)
}

func (c *Controller) Restart(ctx context.Context) (Observation, error) {
	release, err := RuntimeStore(c.options.Home).AcquireStartLock(ctx)
	if err != nil {
		return Observation{}, err
	}
	defer release()

	observation, err := c.options.Inspect(ctx)
	if err != nil {
		return Observation{}, err
	}
	switch observation.State {
	case RuntimeAbsent:
		return c.startLocked(ctx)
	case RuntimeReady, RuntimeStarting, RuntimeFailed:
		switch c.buildOrder(observation) {
		case BuildOlder:
			return Observation{}, daemonDowngradeError()
		case BuildUnknown:
			return Observation{}, daemonBuildOrderUnknownError()
		}
		status, err := c.options.RequestShutdown(ctx, observation, "restart")
		if err != nil {
			return Observation{}, err
		}
		c.reportShutdown(status)
	case RuntimeDraining:
		switch c.buildOrder(observation) {
		case BuildOlder:
			return Observation{}, daemonDowngradeError()
		case BuildUnknown:
			return Observation{}, daemonBuildOrderUnknownError()
		}
		c.reportDrain(observation)
	case RuntimeIncompatible:
		return Observation{}, c.incompatibleError(observation)
	case RuntimeUnresponsive:
		return Observation{}, c.unresponsiveError(observation)
	}
	if err := c.waitForAbsent(ctx); err != nil {
		return Observation{}, err
	}
	return c.startLocked(ctx)
}

func (c *Controller) startLocked(ctx context.Context) (Observation, error) {
	observation, err := c.options.Inspect(ctx)
	if err != nil {
		return Observation{}, err
	}
	switch observation.State {
	case RuntimeAbsent:
		return c.launchAndWait(ctx)
	case RuntimeReady:
		if decideReplacement(
			c.options.Build,
			buildFromObservation(observation),
			revisionTimeAdvertised(observation),
			c.options.Config.AutoRestart,
		) == reuseDaemon {
			return observation, nil
		}
		status, err := c.options.RequestShutdown(ctx, observation, "replacement")
		if err != nil {
			return Observation{}, err
		}
		c.reportShutdown(status)
		if err := c.waitForAbsent(ctx); err != nil {
			return Observation{}, err
		}
		return c.launchAndWait(ctx)
	case RuntimeStarting:
		return c.waitForReady(ctx)
	case RuntimeFailed:
		return Observation{}, c.failedError(observation)
	case RuntimeDraining:
		switch c.buildOrder(observation) {
		case BuildOlder:
			return Observation{}, daemonDowngradeError()
		case BuildUnknown:
			return Observation{}, daemonBuildOrderUnknownError()
		}
		c.reportDrain(observation)
		if err := c.waitForAbsent(ctx); err != nil {
			return Observation{}, err
		}
		return c.launchAndWait(ctx)
	case RuntimeIncompatible:
		return Observation{}, c.incompatibleError(observation)
	case RuntimeUnresponsive:
		return Observation{}, c.unresponsiveError(observation)
	default:
		return Observation{}, errors.New("unknown kwt daemon runtime state")
	}
}

func (c *Controller) launchAndWait(ctx context.Context) (Observation, error) {
	startupCtx, cancel := context.WithTimeout(ctx, c.options.StartTimeout)
	defer cancel()
	free, err := c.waitForOwnerLock(startupCtx)
	if err != nil {
		return Observation{}, service.NewError(
			service.DaemonStartFailed, "another kwt daemon owner is active", true, nil, err,
		)
	}
	if !free {
		return c.waitUntilReady(startupCtx, nil)
	}
	var childExited <-chan error
	var launchErr error
	if c.options.Launch != nil {
		launchErr = c.options.Launch(startupCtx)
	} else {
		exited := make(chan error, 1)
		childExited = exited
		launchErr = c.launchDetached(startupCtx, exited)
	}
	if launchErr != nil {
		return Observation{}, service.NewError(
			service.DaemonStartFailed,
			"kwt daemon failed to start",
			true,
			nil,
			launchErr,
		)
	}
	return c.waitUntilReady(startupCtx, childExited)
}

// ownerLockAttempt is how long waitForOwnerLock waits before it looks for a
// daemon again.
const ownerLockAttempt = 100 * time.Millisecond

// waitForOwnerLock waits until a new daemon can take the owner lock. A stopping
// daemon removes its runtime record first and then lets go of the lock, so the
// lock can be held although Inspect finds no daemon. It returns false when a
// daemon appears instead, such as one that runs in the foreground.
func (c *Controller) waitForOwnerLock(ctx context.Context) (bool, error) {
	for {
		attempt, cancel := context.WithTimeout(ctx, ownerLockAttempt)
		release, err := RuntimeStore(c.options.Home).AcquireOwnerLock(attempt)
		cancel()
		if err == nil {
			release()
			return true, nil
		}
		if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		observation, err := c.options.Inspect(ctx)
		if err != nil || observation.State != RuntimeAbsent {
			return false, err
		}
	}
}

func (c *Controller) waitForReady(ctx context.Context) (Observation, error) {
	startupCtx, cancel := context.WithTimeout(ctx, c.options.StartTimeout)
	defer cancel()
	return c.waitUntilReady(startupCtx, nil)
}

func (c *Controller) waitUntilReady(
	ctx context.Context,
	childExited <-chan error,
) (Observation, error) {
	var lastObservation Observation
	for {
		observation, err := c.options.Inspect(ctx)
		if err != nil {
			return Observation{}, err
		}
		lastObservation = observation
		switch observation.State {
		case RuntimeReady:
			return observation, nil
		case RuntimeFailed:
			return Observation{}, c.failedError(observation)
		}
		exitErr, exited, pollErr := c.waitPollOrExit(ctx, childExited)
		if exited {
			return c.handleChildExit(ctx, exitErr)
		}
		if pollErr != nil {
			return Observation{}, service.NewError(
				service.DaemonStartFailed,
				"kwt daemon did not become ready",
				true,
				nil,
				errors.Join(pollErr, lastObservation.Err),
			)
		}
	}
}

func (c *Controller) handleChildExit(
	ctx context.Context,
	exitErr error,
) (Observation, error) {
	if ctx.Err() == nil {
		observation, err := c.options.Inspect(ctx)
		if err == nil {
			switch observation.State {
			case RuntimeReady:
				return observation, nil
			case RuntimeFailed:
				return Observation{}, c.failedError(observation)
			}
		}
	}
	message := "kwt daemon exited before becoming ready"
	if reason, ok := errors.AsType[startFailure](exitErr); ok {
		message += ": " + string(reason)
	} else {
		message += "; see " + filepath.Join(c.options.Home, backgroundLogName)
	}
	return Observation{}, service.NewError(
		service.DaemonStartFailed,
		message,
		true,
		nil,
		exitErr,
	)
}

func (c *Controller) waitPollOrExit(
	ctx context.Context,
	childExited <-chan error,
) (exitErr error, exited bool, pollErr error) {
	select {
	case exitErr = <-childExited:
		return exitErr, true, nil
	default:
	}
	timer := time.NewTimer(c.options.PollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case exitErr = <-childExited:
		return exitErr, true, nil
	case <-timer.C:
		return nil, false, nil
	}
}

func (c *Controller) waitForAbsent(ctx context.Context) error {
	waitDeadline := time.Now().Add(
		c.options.Config.ReplacementGrace + c.options.CleanupAllowance,
	)
	for {
		observation, err := c.options.Inspect(ctx)
		if err != nil {
			return err
		}
		if observation.State == RuntimeAbsent {
			return nil
		}
		if observation.State == RuntimeDraining {
			c.reportDrain(observation)
			if observation.Status.DrainDeadline != nil {
				waitDeadline = observation.Status.DrainDeadline.Add(
					c.options.CleanupAllowance,
				)
			}
		}
		waitCtx, cancel := context.WithDeadline(ctx, waitDeadline)
		if err := c.waitPoll(waitCtx); err != nil {
			cancel()
			return service.NewError(
				service.DaemonDraining,
				"kwt daemon did not stop before the replacement deadline",
				true,
				map[string]any{"drain_deadline": waitDeadline},
				err,
			)
		}
		cancel()
	}
}

func (c *Controller) waitPoll(ctx context.Context) error {
	timer := time.NewTimer(c.options.PollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Controller) reportDrain(observation Observation) {
	deadline := "unknown"
	if observation.Status.DrainDeadline != nil {
		deadline = observation.Status.DrainDeadline.Format(time.RFC3339)
	}
	_, _ = fmt.Fprintf(
		c.options.Progress,
		"daemon draining, waiting on %d leases until %s\n",
		observation.Status.ActiveLeases,
		deadline,
	)
}

func (c *Controller) reportShutdown(status Status) {
	if status.State == StateDraining || status.DrainDeadline != nil {
		c.reportDrain(Observation{State: RuntimeDraining, Status: status})
	}
}

func (c *Controller) incompatibleError(observation Observation) error {
	return service.NewError(
		service.DaemonIncompatible,
		"the running kwt daemon uses an incompatible API",
		false,
		nil,
		observation.Err,
	)
}

func (c *Controller) unresponsiveError(observation Observation) error {
	return service.NewError(
		service.DaemonUnresponsive,
		"the running kwt daemon owner is unresponsive",
		true,
		nil,
		observation.Err,
	)
}

func (c *Controller) failedError(observation Observation) error {
	var cause error
	if observation.Status.LastError != nil {
		cause = errors.New(observation.Status.LastError.Message)
	}
	return service.NewError(
		service.DaemonStartFailed,
		"the running kwt daemon is in a failed state",
		true,
		nil,
		cause,
	)
}

func daemonDowngradeError() error {
	return service.NewError(
		service.DaemonDowngradeRefused,
		"an older kwt cannot replace a newer daemon",
		false,
		nil,
		nil,
	)
}

func daemonBuildOrderUnknownError() error {
	return service.NewError(
		service.DaemonBuildOrderUnknown,
		"kwt cannot prove whether it is newer than the running daemon",
		false,
		nil,
		nil,
	)
}

// startFailure is the reason a daemon child gave before it exited.
type startFailure string

func (f startFailure) Error() string { return string(f) }

// ReportStartFailure tells the client that launched this daemon child why the
// child is exiting. The log cannot carry the reason when the disk is full.
//
// The child's standard input is the write end of the client's pipe. Go ends a
// process that writes to a broken standard output or error, but not one that
// writes to a broken standard input, so a client that has gone does no harm.
// The message fits in an empty pipe, so the write cannot block either.
func ReportStartFailure(home string, err error) {
	if err == nil {
		return
	}
	message := privateDiagnostic(
		err,
		processDiagnosticSecrets("", configuredFleetTokenEnvironment(home)),
	)
	if isDiskFull(err) {
		// The daemon writes only below home, and worktrees can be on another disk.
		message += "; free space on the disk that holds " + home
	}
	_, _ = os.Stdin.WriteString(message)
}

func (c *Controller) launchDetached(ctx context.Context, exited chan<- error) error {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = devNull.Close() }()
	failure, childFailure, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = childFailure.Close() }()
	err = kitdaemon.StartDetached(ctx, kitdaemon.StartDetachedOptions{
		Executable: c.options.Executable,
		Dir:        c.options.Home, // Do not keep the invoking worktree busy.
		Args:       []string{"serve", "--daemon-child"},
		Env: environmentWithCanonicalHome(
			c.options.Environment,
			c.options.Home,
		),
		Stdin:           childFailure, // See ReportStartFailure.
		Stdout:          devNull,
		Stderr:          devNull,
		RefuseEphemeral: !c.options.AllowEphemeral,
		Exited: func(err error) {
			reason := make([]byte, 2*maximumDiagnosticBytes)
			if size, _ := failure.Read(reason); size > 0 {
				err = startFailure(reason[:size])
			}
			_ = failure.Close()
			exited <- err
		},
	})
	if err != nil {
		_ = failure.Close()
	}
	return err
}

func requestShutdown(
	ctx context.Context,
	observation Observation,
	reason string,
) (Status, error) {
	if observation.Client == nil {
		return Status{}, service.NewError(
			service.Conflict,
			"the running kwt daemon was not proof-verified",
			false,
			nil,
			nil,
		)
	}
	response, err := observation.Client.Shutdown(ctx, reason)
	return response.Status, err
}

func comparableVersion(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	if value[0] != 'v' {
		value = "v" + value
	}
	if !semver.IsValid(value) {
		return "", false
	}
	return value, true
}

func decideReplacement(
	client Build,
	running Build,
	runningAdvertisedTime bool,
	policy string,
) replacementDecision {
	if policy != "newer" {
		return reuseDaemon
	}
	if CompareBuilds(client, running, runningAdvertisedTime) == BuildNewer {
		return replaceDaemon
	}
	return reuseDaemon
}

func buildFromObservation(observation Observation) Build {
	return Build{
		Version:      observation.Status.Version,
		Revision:     observation.Status.Revision,
		RevisionTime: observation.Status.RevisionTime,
	}
}

func revisionTimeAdvertised(observation Observation) bool {
	_, present := observation.Record.Metadata[metadataRevisionTime]
	return present
}

func (c *Controller) buildOrder(observation Observation) BuildOrder {
	return CompareBuilds(
		c.options.Build,
		buildFromObservation(observation),
		revisionTimeAdvertised(observation),
	)
}

// DaemonRegistryDirEnv passes the caller's resolved registry directory into
// the detached daemon child before KWT_HOME is injected into the child env.
const DaemonRegistryDirEnv = "KWT_DAEMON_REGISTRY_DIR"

func environmentWithCanonicalHome(environment []string, home string) []string {
	lookup := func(key string) string {
		for i := len(environment) - 1; i >= 0; i-- {
			name, val, ok := strings.Cut(environment[i], "=")
			if ok && strings.EqualFold(name, key) {
				return val
			}
		}
		return ""
	}
	userHome := lookup("HOME")
	if userHome == "" {
		userHome = lookup("USERPROFILE")
	}
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	regDir := registry.DirFor(home, userHome, lookup)

	result := make([]string, 0, len(environment)+3)
	for _, value := range environment {
		name, _, ok := strings.Cut(value, "=")
		if ok && (strings.EqualFold(name, "KWT_HOME") || strings.EqualFold(name, DaemonRegistryDirEnv) || name == "PWD") {
			continue
		}
		result = append(result, value)
	}
	return append(result, "KWT_HOME="+home, DaemonRegistryDirEnv+"="+regDir, "PWD="+home)
}
