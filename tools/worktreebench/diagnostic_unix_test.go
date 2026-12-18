//go:build unix

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestInputReviewResultWriteErrorAfterRunFailure(t *testing.T) {
	c := testConfig(t)
	c.Targets, c.Concurrency, c.Rounds = []string{"git"}, []int{1}, 1
	c.command = func(context.Context, string, string) error {
		resultFile := filepath.Join(c.Out, "samples.json")
		var resultInfo unix.Stat_t
		if err := unix.Stat(resultFile, &resultInfo); err != nil {
			return err
		}
		readOnly, err := os.Open(os.DevNull)
		if err != nil {
			return err
		}
		defer readOnly.Close()
		for fd := 3; fd < 1024; fd++ {
			var info unix.Stat_t
			if unix.Fstat(fd, &info) == nil && info.Dev == resultInfo.Dev && info.Ino == resultInfo.Ino {
				if err := unix.Dup2(int(readOnly.Fd()), fd); err != nil {
					return err
				}
				return errors.New("synthetic command failure")
			}
		}
		return errors.New("result descriptor not found")
	}
	r, err := benchmark(t.Context(), c, io.Discard, false)
	if r.RetainedRoot != "" {
		t.Cleanup(func() { _ = os.RemoveAll(r.RetainedRoot) })
	}
	if len(r.Samples) != 1 || r.Samples[0].Error != "synthetic command failure" {
		t.Fatalf("fixture did not induce the intended failure: result=%+v err=%v", r, err)
	}
	if err == nil || !strings.Contains(err.Error(), "benchmark failed") || !errors.Is(err, unix.EBADF) {
		t.Fatalf("expected both run and result-write errors, got %v", err)
	}
}
