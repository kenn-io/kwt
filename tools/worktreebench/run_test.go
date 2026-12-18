package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("WORKTREEBENCH_CHILD") == "1" {
		data, err := os.ReadFile(os.Args[1])
		var manifest []manifestEntry
		if err == nil {
			err = json.Unmarshal(data, &manifest)
		}
		if err == nil {
			err = checkChild(".", manifest, os.Getenv("WORKTREEBENCH_RUN_ID"))
		}
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}
func testConfig(t *testing.T) benchConfig {
	t.Helper()
	return benchConfig{Out: filepath.Join(t.TempDir(), "out"), Tmp: t.TempDir(), Seed: 42, Files: 2, IgnoredFiles: 3, Rounds: 2, Concurrency: []int{1, 2}, Targets: []string{"git", "kwt-shared-create", "kwt-shared-warm"}}
}
func TestBenchmarkTargetsAndReuse(t *testing.T) {
	c := testConfig(t)
	r, err := benchmark(t.Context(), c, io.Discard, false)
	if err != nil {
		t.Fatalf("%v: %+v", err, r)
	}
	if r.RetainedRoot != "" || len(r.Groups) != 12 {
		t.Fatalf("result: %+v", r)
	}
	for _, g := range r.Groups {
		if g.Failed || g.LeakedRegistrations == nil || len(g.LeakedRegistrations) > 0 || g.LeftoverEntries != 0 || g.Leftover.Apparent != 0 || g.Leftover.Allocated != nil && *g.Leftover.Allocated != 0 {
			t.Fatalf("group: %+v", g)
		}
	}
	data, err := os.ReadFile(filepath.Join(c.Out, "samples.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got benchResult
	if err = json.Unmarshal(data, &got); err != nil || got.Version != 1 || len(got.Groups) != 12 {
		t.Fatalf("JSON: %+v %v", got, err)
	}
	for _, n := range c.Concurrency {
		for _, target := range c.Targets {
			var first, reuse string
			for _, s := range r.Samples {
				if s.Concurrency == n && s.Target == target {
					if s.Class == "first" {
						first = filepath.Dir(s.Path)
					} else {
						reuse = filepath.Dir(s.Path)
					}
				}
			}
			if first == "" || first != reuse {
				t.Fatalf("fixture not reused for %s %d", target, n)
			}
		}
	}
}

func TestFailedSummaryOmitsMissingStatistics(t *testing.T) {
	c := testConfig(t)
	c.Targets, c.Concurrency, c.Rounds = []string{"git"}, []int{1}, 1
	c.command = func(context.Context, string, string) error { return errors.New("failed child") }
	var out bytes.Buffer
	r, err := benchmark(t.Context(), c, &out, false)
	if r.RetainedRoot != "" {
		t.Cleanup(func() { os.RemoveAll(r.RetainedRoot) })
	}
	if err == nil {
		t.Fatal("expected benchmark failure")
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, " n=0 ") && (strings.Contains(line, "median=") || strings.Contains(line, "range=")) {
			t.Errorf("missing values rendered as statistics: %s", line)
		}
	}
}
func TestChildChecksSizes(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 3, 1, 12, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(filepath.Join(f.Repo, "deps/000/data-000000.bin"), 0); err != nil {
		t.Fatal(err)
	}
	if err = checkChild(f.Repo, f.Manifest, "run"); err == nil {
		t.Fatal("truncated dependency accepted")
	}
}
func TestFailureStillCleans(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
	samples, g, err := runGroup(t.Context(), target, 1, time.Now, func(context.Context, string, string) error { return errors.New("child failed") })
	if err != nil || !samples[0].Failed || samples[0].Reason != "command" || !g.Failed || len(g.LeakedRegistrations) > 0 || g.LeftoverEntries != 0 {
		t.Fatalf("%+v %+v %v", samples, g, err)
	}
}
func TestCancellationWritesJSON(t *testing.T) {
	c := testConfig(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r, err := benchmark(ctx, c, io.Discard, false)
	if err == nil || r.RetainedRoot == "" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err = os.Stat(filepath.Join(c.Out, "samples.json")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(r.RetainedRoot) })
}

func TestBenchmarkPreservesExistingResultsOnFailure(t *testing.T) {
	c := testConfig(t)
	if err := os.MkdirAll(c.Out, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.Out, "samples.json")
	const previous = "previous benchmark results\n"
	if err := os.WriteFile(path, []byte(previous), 0600); err != nil {
		t.Fatal(err)
	}
	c.Tmp = filepath.Join(t.TempDir(), "missing")
	if _, err := benchmark(t.Context(), c, io.Discard, false); err == nil {
		t.Fatal("expected benchmark failure")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != previous {
		t.Fatalf("existing results changed: %q, %v", data, err)
	}
}
func TestInterruptedAddReportsRegistration(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("shell hook")
	}
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(f.Repo, ".git", "hooks", "post-checkout")
	if err = os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
	target.gitArgs = nil
	s, g, err := runGroup(t.Context(), target, 1, time.Now, func(context.Context, string, string) error { return nil })
	if err != nil || s[0].Reason != "checkout" || !strings.HasSuffix(s[0].Path, "checkout-0") || len(g.LeakedRegistrations) != 1 || g.LeakedRegistrations[0] != "dest/checkout-0" {
		t.Fatalf("%+v %+v %v", s, g, err)
	}
}
func TestValidateDuplicates(t *testing.T) {
	c := testConfig(t)
	c.Targets = []string{"git", "git"}
	if c.validate() == nil {
		t.Fatal("duplicate target")
	}
	c = testConfig(t)
	c.Concurrency = []int{1, 1}
	if c.validate() == nil {
		t.Fatal("duplicate concurrency")
	}
}
func TestCorruptionFailsVerification(t *testing.T) {
	for _, which := range []string{"source", "checkout"} {
		t.Run(which, func(t *testing.T) {
			f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			target, err := newTarget(t.Context(), "git", f)
			if err != nil {
				t.Fatal(err)
			}
			s, g, err := runGroup(t.Context(), target, 1, time.Now, func(_ context.Context, path, id string) error {
				if err := checkChild(path, f.Manifest, id); err != nil {
					return err
				}
				if which == "source" {
					path = f.Repo
				}
				return os.WriteFile(filepath.Join(path, "source/000000.dat"), []byte("corrupt"), 0600)
			})
			if err != nil || !s[0].Failed || s[0].Reason != "verification" || !g.Failed {
				t.Fatalf("%+v %+v %v", s, g, err)
			}
		})
	}
}

func TestSiblingCorruptionRejectsWholeGroup(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
	samples, group, err := runGroup(t.Context(), target, 2, time.Now, func(_ context.Context, path, id string) error {
		if err := checkChild(path, f.Manifest, id); err != nil {
			return err
		}
		if strings.HasSuffix(path, "checkout-0") {
			return os.WriteFile(filepath.Join(path, "source/000000.dat"), []byte("corrupt"), 0600)
		}
		return nil
	})
	if err != nil || !group.Failed {
		t.Fatalf("group: %+v, error: %v", group, err)
	}
	for _, s := range samples {
		if !s.Failed || s.Reason != "verification" {
			t.Errorf("accepted sample despite sibling corruption: %+v", s)
		}
	}
}

func TestLeftoverEntries(t *testing.T) {
	for _, kind := range []string{"dir", "file"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "empty")
			var err error
			if kind == "dir" {
				err = os.Mkdir(path, 0700)
			} else {
				err = os.WriteFile(path, nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, n, err := measure(root, true, nil)
			if err != nil || n != 1 {
				t.Fatalf("entries=%d error=%v", n, err)
			}
		})
	}
}
func TestFixtureDeterministic(t *testing.T) {
	root := t.TempDir()
	a, err := makeFixtureWithCount(t.Context(), filepath.Join(root, "a"), 42, 3, 9, 3)
	if err != nil {
		t.Fatal(err)
	}
	b, err := makeFixtureWithCount(t.Context(), filepath.Join(root, "b"), 42, 3, 9, 3)
	if err != nil {
		t.Fatal(err)
	}
	if a.Commit != b.Commit {
		t.Fatal("commit differs")
	}
	x, _ := json.Marshal(a.Manifest)
	y, _ := json.Marshal(b.Manifest)
	if string(x) != string(y) {
		t.Fatal("manifest differs")
	}
	count := 0
	for _, e := range a.Manifest {
		if strings.HasPrefix(e.Path, "deps/") {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("dependencies %d", count)
	}
}
func TestClockMeasuresWorkWithoutInspection(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "git", f)
	if err != nil {
		t.Fatal(err)
	}
	var tick atomic.Int64
	clock := func() time.Time { return time.Unix(0, tick.Add(1)) }
	s, g, err := runGroup(t.Context(), target, 1, clock, func(_ context.Context, path, id string) error { return checkChild(path, f.Manifest, id) })
	if err != nil || g.Wall != 12 || g.Inspection != 1 || s[0].Phases["checkout"] != 1 || s[0].Phases["cleanup"] != 1 {
		t.Fatalf("samples=%+v group=%+v error=%v", s, g, err)
	}
}
func TestBenchmarkRetainsFailureAndLeftovers(t *testing.T) {
	for _, kind := range []string{"child", "directory", "file"} {
		t.Run(kind, func(t *testing.T) {
			c := testConfig(t)
			c.Targets = []string{"git"}
			c.Concurrency = []int{1}
			c.Rounds = 1
			c.command = func(_ context.Context, path, id string) error {
				if kind == "child" {
					return errors.New("failed child")
				}
				if err := checkChild(path, manifestForTest(t, path), id); err != nil {
					return err
				}
				extra := filepath.Join(filepath.Dir(path), "leftover")
				if kind == "directory" {
					return os.Mkdir(extra, 0700)
				}
				return os.WriteFile(extra, nil, 0600)
			}
			r, err := benchmark(t.Context(), c, io.Discard, false)
			if err == nil || r.RetainedRoot == "" || len(r.Groups) != 1 || !r.Groups[0].Failed {
				t.Fatalf("result %+v error %v", r, err)
			}
			if len(r.Groups[0].LeakedRegistrations) != 0 {
				t.Fatalf("leaks %+v", r.Groups[0])
			}
			if kind == "child" && r.Samples[0].Reason != "command" {
				t.Fatalf("sample %+v", r.Samples[0])
			}
			if kind != "child" && r.Groups[0].LeftoverEntries != 1 {
				t.Fatalf("group %+v", r.Groups[0])
			}
			t.Cleanup(func() { os.RemoveAll(r.RetainedRoot) })
		})
	}
}
func manifestForTest(t *testing.T, path string) []manifestEntry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(path)), "manifest.json"))
	if err != nil {
		t.Error(err)
		return nil
	}
	var m []manifestEntry
	if err = json.Unmarshal(data, &m); err != nil {
		t.Error(err)
	}
	return m
}
func TestWarmLeavesOnlyPoolLock(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "kwt-shared-warm", f)
	if err != nil {
		t.Fatal(err)
	}
	_, g, err := runGroup(t.Context(), target, 1, time.Now, func(_ context.Context, path, id string) error { return checkChild(path, f.Manifest, id) })
	if err != nil || g.Failed {
		t.Fatalf("%+v %v", g, err)
	}
	entries, err := os.ReadDir(filepath.Join(f.Root, "spares"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "bench-pool.lock" {
		t.Fatalf("spares=%v err=%v", entries, err)
	}
}

func TestWarmFirstCheckIncludesPreparation(t *testing.T) {
	f, err := makeFixtureWithCount(t.Context(), filepath.Join(t.TempDir(), "fixture"), 1, 1, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := newTarget(t.Context(), "kwt-shared-warm", f)
	if err != nil {
		t.Fatal(err)
	}
	var tick atomic.Int64
	clock := func() time.Time { return time.Unix(0, tick.Add(1)) }
	s, g, err := runGroup(t.Context(), target, 1, clock, func(_ context.Context, path, id string) error { return checkChild(path, f.Manifest, id) })
	if err != nil || g.Failed || s[0].Phases["to_first_check"] != 4 {
		t.Fatalf("samples=%+v group=%+v err=%v", s, g, err)
	}
}

func TestBenchmarkContinuesWithoutReusingFailedFixture(t *testing.T) {
	c := testConfig(t)
	c.Targets = []string{"git", "kwt-shared-create"}
	c.Concurrency = []int{1}
	c.Rounds = 2
	c.command = func(_ context.Context, path, id string) error {
		if strings.HasPrefix(id, "git-0-") {
			if err := os.WriteFile(filepath.Join(filepath.Dir(path), "evidence"), []byte("preserve"), 0600); err != nil {
				return err
			}
			return errors.New("child failed")
		}
		return checkChild(path, manifestForTest(t, path), id)
	}
	r, err := benchmark(t.Context(), c, io.Discard, false)
	if err == nil || !strings.Contains(err.Error(), "incomplete") || r.RetainedRoot == "" {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	t.Cleanup(func() { os.RemoveAll(r.RetainedRoot) })
	if len(r.Groups) != 3 {
		t.Fatalf("groups=%+v", r.Groups)
	}
	for _, g := range r.Groups {
		if g.Target == "git" && g.Round != 0 || g.Target != "git" && g.Failed {
			t.Fatalf("group=%+v", g)
		}
	}
	data, err := os.ReadFile(filepath.Join(r.RetainedRoot, "1-git", "dest", "evidence"))
	if err != nil || string(data) != "preserve" {
		t.Fatalf("evidence=%q err=%v", data, err)
	}
}

func TestInFlightCancellationCleansAcquiredCheckout(t *testing.T) {
	c := testConfig(t)
	c.Targets = []string{"git"}
	c.Concurrency = []int{1}
	c.Rounds = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.command = func(ctx context.Context, path, id string) error { cancel(); <-ctx.Done(); return ctx.Err() }
	r, err := benchmark(ctx, c, io.Discard, false)
	if !errors.Is(err, context.Canceled) || r.RetainedRoot == "" || len(r.Groups) != 1 || !r.Groups[0].Failed || len(r.Groups[0].LeakedRegistrations) != 0 || r.Groups[0].LeftoverEntries != 0 {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	t.Cleanup(func() { os.RemoveAll(r.RetainedRoot) })
	if _, err := os.Stat(filepath.Join(c.Out, "samples.json")); err != nil {
		t.Fatal(err)
	}
}
