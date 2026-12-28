package main

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"go.kenn.io/kwt/worktree"
)

func TestGitMutationsWaitForRegistration(t *testing.T) {
	for _, operation := range []string{"checkout", "cleanup"} {
		t.Run(operation, func(t *testing.T) {
			f, target := newTestTarget(t, "git")
			ledger := targetLedger{path: filepath.Join(f.Root, "checkout")}
			if operation == "cleanup" {
				if err := target.checkout(t.Context(), &ledger); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				done := make(chan error, 1)
				err := target.repo.WithLock(t.Context(), func(*worktree.Scope) error {
					// Git opens commondir before writing its contents during worktree add.
					// Hold that intermediate state until the competing operation waits.
					registration := filepath.Join(f.Repo, ".git", "worktrees", "initializing")
					if err := os.MkdirAll(registration, 0700); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(registration, "gitdir"), []byte(filepath.Join(f.Root, "initializing", ".git")+"\n"), 0600); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(registration, "commondir"), nil, 0600); err != nil {
						return err
					}
					go func() {
						if operation == "checkout" {
							done <- target.checkout(t.Context(), &ledger)
						} else {
							done <- target.cleanupCheckout(t.Context(), &ledger)
						}
					}()
					synctest.Wait()
					select {
					case err := <-done:
						t.Errorf("%s ran while registration was incomplete: %v", operation, err)
						done <- err
					default:
					}
					return os.RemoveAll(registration)
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
			if operation == "checkout" && ledger.completed {
				if err := target.cleanupCheckout(t.Context(), &ledger); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
