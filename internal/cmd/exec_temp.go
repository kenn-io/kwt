package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/worktree"
)

func runExecTemp(ctx context.Context, args *execArgs) (err error) {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	checkout, err := worktree.CreateTemporary(ctx, git.NewForInventory(ctx, "", nil), args.rev)
	if err != nil {
		return err
	}
	defer func() {
		if args.keep {
			fmt.Fprintln(os.Stderr, "kept temporary checkout:", checkout.Path())
			return
		}
		// Cancellation of the command must not interrupt disposal of its writes.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, checkout.Discard(cleanup))
	}()

	select {
	case sig := <-signals:
		return &signalExitError{code: 128 + int(sig.(syscall.Signal))}
	default:
	}
	child := exec.CommandContext(ctx, args.commandArgs[0], args.commandArgs[1:]...)
	child.Dir = checkout.Path()
	child.Env = git.WithoutRepositoryBindings(child.Environ())
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	for {
		select {
		case sig := <-signals:
			_ = child.Process.Signal(sig)
		case err := <-done:
			if exit, ok := errors.AsType[*exec.ExitError](err); ok {
				if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					return &signalExitError{code: 128 + int(status.Signal()), cause: err}
				}
			}
			return err
		}
	}
}
