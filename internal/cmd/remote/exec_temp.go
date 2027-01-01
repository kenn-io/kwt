package remote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/safeguard"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/scratch"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
)

func runExecTemp(ctx context.Context, args *execArgs) error {
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return fmt.Errorf("load global credential policy: %w", err)
	}
	protected := credentials.ProtectedNames(snapshot.Config)
	signals := make(chan os.Signal, 2)
	notifyUnlessIgnored(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	acquire, cancel := context.WithCancel(ctx)
	defer cancel()
	type acquisition struct {
		checkout *worktree.TemporaryCheckout
		err      error
	}
	created := make(chan acquisition, 1)
	go func() {
		checkout, err := worktree.CreateTemporary(acquire, git.NewForInventory(acquire, "", protected), args.rev, func() {
			fmt.Fprintln(os.Stderr, "kwt: waiting for another kwt command to finish in this repository")
		})
		created <- acquisition{checkout, err}
	}()
	var result acquisition
	var interrupted error
	select {
	case result = <-created:
	case sig := <-signals:
		interrupted = &cli.SignalExitError{Code: 128 + int(sig.(syscall.Signal))}
		cancel()
		result = <-created
	}
	checkout, err := result.checkout, result.err
	if err != nil {
		return errors.Join(interrupted, err)
	}
	defer func() {
		if args.keep {
			fmt.Fprintln(os.Stderr, "kept temporary checkout:", utils.Printable(checkout.Path()))
			return
		}
		if err := discardTemporary(ctx, checkout, signals); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()

	if interrupted != nil {
		return interrupted
	}
	select {
	case sig := <-signals:
		return &cli.SignalExitError{Code: 128 + int(sig.(syscall.Signal))}
	default:
	}
	return runChild(execChild(ctx, args.commandArgs, checkout.Path(), protected), signals)
}

// discardTemporary removes the checkout after its command. SIGINT or SIGTERM
// stops only a wait for another kwt command; a hangup does not.
func discardTemporary(ctx context.Context, checkout *worktree.TemporaryCheckout, signals <-chan os.Signal) error {
	// Cancellation of the command must not interrupt disposal of its writes.
	// Discard bounds its own wait and removal.
	wait, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	checkout.OtherWorktrees = safeguard.KnownWorktrees(wait)
	return checkout.Discard(wait, func() {
		fmt.Fprintln(os.Stderr, "kwt: waiting for another kwt command to finish before removing", utils.Printable(checkout.Path()))
		// These were meant for the command that has ended.
		for len(signals) > 0 {
			<-signals
		}
		go func() {
			for {
				select {
				case sig := <-signals:
					if sig != syscall.SIGHUP {
						stop()
						return
					}
				case <-wait.Done():
					return
				}
			}
		}()
	})
}

// childSignalError maps signal termination to the shell's conventional status.
func childSignalError(err error) error {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return &cli.SignalExitError{Code: 128 + int(status.Signal()), Cause: err}
		}
	}
	return err
}

func execChild(ctx context.Context, argv []string, dir string, protected []string) *exec.Cmd {
	child := exec.CommandContext(ctx, argv[0], argv[1:]...)
	child.Dir = dir
	stripped := append(append([]string(nil), protected...), scratch.EnvVar)
	child.Env = credentials.StripEnvironment(git.WithoutRepositoryBindings(child.Environ()), stripped)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	return child
}
