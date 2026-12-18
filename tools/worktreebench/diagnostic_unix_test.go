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

func TestResultWriteErrorAfterRunFailure(t *testing.T) {
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	runErr := errors.New("synthetic run failure")
	err = errors.Join(runErr, writeResultFile(file, benchResult{}))
	if !errors.Is(err, runErr) || !errors.Is(err, unix.EBADF) || !strings.Contains(err.Error(), "synthetic run failure") {
		t.Fatalf("expected both errors: %v", err)
	}
}

func TestUnmeasuredFootprintFailsGroup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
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
