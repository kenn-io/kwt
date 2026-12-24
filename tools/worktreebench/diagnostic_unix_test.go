//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestUnmeasuredFootprintFailsGroup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	f, target := newTestTarget(t, "git")
	blocked := filepath.Join(f.Root, "dest", "blocked")
	t.Cleanup(func() { _ = os.Chmod(blocked, 0700) })
	_, group, err := runGroup(t.Context(), target, 1, time.Now, func(_ context.Context, path, id string) error {
		if err := checkChild(path, f.Manifest, id); err != nil {
			return err
		}
		if err := os.Mkdir(blocked, 0700); err != nil {
			return err
		}
		return os.Chmod(blocked, 0)
	})
	if err == nil || !group.Failed {
		t.Fatalf("group with unmeasured leftovers passed: %+v err=%v", group, err)
	}
}

func TestTerminationSavesFinishedRounds(t *testing.T) {
	c := testConfig(t)
	c.Targets, c.Concurrency, c.Rounds = []string{"git"}, []int{1}, 2
	c.command = func(ctx context.Context, path, id string) error {
		if strings.HasPrefix(id, "git-1-") {
			if err := unix.Kill(os.Getpid(), unix.SIGTERM); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		return checkChild(path, manifestForTest(t, path), id)
	}
	if err := run(c); !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want cancellation", err)
	}
	doc := readResultForTest(t, filepath.Join(c.Out, "samples.json"))
	if len(doc.Groups) != 2 || doc.Groups[0].Failed || !doc.Groups[1].Failed {
		t.Fatalf("saved groups = %+v, want one finished and one canceled", doc.Groups)
	}
}
