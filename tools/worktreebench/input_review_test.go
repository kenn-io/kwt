package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInputReviewNumericOverflow(t *testing.T) {
	c := testConfig(t)
	c.IgnoredMB = math.MaxInt/(1024*1024) + 1
	if err := c.validate(); err == nil {
		t.Fatal("accepted MiB value that overflows byte conversion")
	}
}

func TestInputReviewConcurrencyBound(t *testing.T) {
	c := testConfig(t)
	c.Concurrency = []int{math.MaxInt}
	if err := c.validate(); err == nil {
		t.Fatal("accepted unbounded worker count")
	}
}

func TestInputReviewCLI(t *testing.T) {
	for _, arg := range []string{"-h", "--help"} {
		t.Run(arg, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=TestInputReviewCLIHelper", "--", arg)
			cmd.Env = append(os.Environ(), "WORKTREEBENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "-concurrency") || !strings.Contains(string(out), "-out") {
				t.Fatalf("help: %s; error: %v", out, err)
			}
		})
	}
	t.Run("output path error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "existing-file")
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=TestInputReviewCLIHelper", "--", "-out", path)
		cmd.Env = append(os.Environ(), "WORKTREEBENCH_TEST_MAIN=1")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), path) || strings.Contains(string(out), "see samples.json") {
			t.Fatalf("output: %s; error: %v", out, err)
		}
	})
}

func TestInputReviewCLIHelper(t *testing.T) {
	if os.Getenv("WORKTREEBENCH_TEST_MAIN") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			main()
			return
		}
	}
	t.Fatal("missing separator")
}

func TestInputReviewPhaseCause(t *testing.T) {
	c := testConfig(t)
	c.Targets, c.Concurrency, c.Rounds = []string{"git"}, []int{1}, 1
	c.command = func(context.Context, string, string) error { return errors.New("synthetic disk full") }
	r, err := benchmark(t.Context(), c, os.Stdout, false)
	if r.RetainedRoot != "" {
		t.Cleanup(func() { _ = os.RemoveAll(r.RetainedRoot) })
	}
	if err == nil {
		t.Fatal("expected failure")
	}
	data, readErr := os.ReadFile(filepath.Join(c.Out, "samples.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "synthetic disk full") {
		t.Fatalf("phase cause missing from results: %s", data)
	}
}

func TestInputReviewRepositoryLeftover(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
	_, group, err := runGroup(t.Context(), target, 1, time.Now, func(_ context.Context, path, id string) error {
		if err := checkChild(path, f.Manifest, id); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(f.Repo, ".git", "objects", "review-leftover"), []byte(strings.Repeat("x", 8192)), 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
	if group.Leftover.Apparent < 8192 {
		t.Fatalf("repository storage absent from leftover: %+v", group.Leftover)
	}
}

func TestInputReviewRepositoryBaselineExcludesFixture(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 64, 1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := groupFootprint(f)
	if err != nil || before.Apparent == 0 {
		t.Fatalf("fixture generation left no repository storage to exclude: %+v, error: %v", before, err)
	}
	_, group, err := runGroup(t.Context(), target, 1, time.Now, func(_ context.Context, path, id string) error { return checkChild(path, f.Manifest, id) })
	if err != nil || group.Failed || group.Leftover.Apparent != 0 || group.LeftoverEntries != 0 || group.Leftover.Allocated != nil && *group.Leftover.Allocated != 0 {
		t.Fatalf("clean run reported growth: %+v, error: %v", group, err)
	}
}

func TestInputReviewRepositoryGrowthRetained(t *testing.T) {
	c := testConfig(t)
	c.Targets, c.Concurrency, c.Rounds = []string{"git"}, []int{1}, 1
	c.command = func(_ context.Context, path, id string) error {
		if err := checkChild(path, manifestForTest(t, path), id); err != nil {
			return err
		}
		repo := filepath.Join(filepath.Dir(filepath.Dir(path)), "repo")
		return os.WriteFile(filepath.Join(repo, ".git", "objects", "review-leftover"), []byte("evidence"), 0600)
	}
	r, err := benchmark(t.Context(), c, io.Discard, false)
	if r.RetainedRoot != "" {
		t.Cleanup(func() { _ = os.RemoveAll(r.RetainedRoot) })
	}
	if err == nil || r.RetainedRoot == "" || len(r.Groups) != 1 || !r.Groups[0].Failed || r.Groups[0].Leftover.Apparent < int64(len("evidence")) || r.Groups[0].LeftoverEntries != 1 {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	data, err := os.ReadFile(filepath.Join(r.RetainedRoot, "1-git", "repo", ".git", "objects", "review-leftover"))
	if err != nil || string(data) != "evidence" {
		t.Fatalf("evidence=%q err=%v", data, err)
	}
}

func TestUsagePlus(t *testing.T) {
	a, b := int64(4096), int64(1024)
	got := usage{Apparent: 10, Allocated: &a}.plus(usage{Apparent: 4, Allocated: &b}, -1)
	if got.Apparent != 6 || got.Allocated == nil || *got.Allocated != 3072 || a != 4096 {
		t.Fatalf("got %+v", got)
	}
	got = usage{Apparent: 10, Allocated: &a}.plus(usage{Apparent: 4, AllocationUnavailable: "n/a"}, -1)
	if got.Allocated != nil || got.AllocationUnavailable != "n/a" {
		t.Fatalf("got %+v", got)
	}
}

func TestInputReviewCleanupPreservesCommandError(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
	samples, group, err := runGroup(t.Context(), target, 1, time.Now, func(ctx context.Context, path, _ string) error {
		if _, err := runGit(ctx, f, "worktree", "lock", "--reason", "synthetic cleanup failure", path); err != nil {
			return err
		}
		return errors.New("synthetic command failure")
	})
	if err != nil || !group.Failed || len(samples) != 1 || samples[0].Reason != "command" || !strings.Contains(samples[0].Error, "synthetic command failure") {
		t.Fatalf("samples=%+v group=%+v err=%v", samples, group, err)
	}
	if !strings.Contains(samples[0].Error, "locked") {
		t.Fatalf("cleanup failure missing from sample: %+v", samples[0])
	}
}
