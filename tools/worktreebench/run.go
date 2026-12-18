package main

import (
	"context"
	"fmt"
	"go.kenn.io/kwt/internal/filesystem"
	"go.kenn.io/kwt/internal/utils"
	appworktree "go.kenn.io/kwt/internal/worktree"
	"os"
	"path/filepath"
	"sync"
	"time"
)

func runGroup(ctx context.Context, t *target, n int, clock func() time.Time, command func(context.Context, string, string) error) ([]sample, groupMetrics, error) {
	f := t.fixture
	dest := filepath.Join(f.Root, "dest")
	spares := filepath.Join(f.Root, "spares")
	for _, p := range []string{dest, spares} {
		if err := os.MkdirAll(p, 0700); err != nil {
			return nil, groupMetrics{}, err
		}
	}
	samples := make([]sample, n)
	ledgers := make([]targetLedger, n)
	var wg sync.WaitGroup
	start := clock()
	for i := range n {
		ledgers[i] = targetLedger{path: filepath.Join(dest, fmt.Sprintf("checkout-%d", i)), spare: filepath.Join(spares, fmt.Sprintf("spare-%d", i)), marker: fmt.Sprintf("bench-marker-%d", i), pool: "bench-pool.lock"}
		samples[i] = sample{Target: t.name, Concurrency: n, Path: ledgers[i].path, Phases: map[string]int64{}}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, l := &samples[i], &ledgers[i]
			phase := func(name string, fn func() error) bool {
				begin := clock()
				err := fn()
				s.Phases[name] = int64(clock().Sub(begin))
				if err != nil {
					s.Failed = true
					s.Reason, s.Error = name, err.Error()
					return false
				}
				return true
			}
			if t.name == "kwt-shared-warm" && !phase("prepare", func() error { return t.prepare(ctx, l) }) {
				return
			}
			if !phase("checkout", func() error { return t.checkout(ctx, l) }) {
				return
			}
			if !phase("setup", func() error {
				errs := appworktree.CopyFilesWithGlob(filesystem.NewStandardFileSystem(), f.Repo, l.path, []string{"deps/**"})
				if len(errs) > 0 {
					return errs[0]
				}
				return nil
			}) {
				return
			}
			id := fmt.Sprintf("%s-%d-%d", t.name, t.round, i)
			if !phase("command", func() error { return command(ctx, l.path, id) }) {
				return
			}
			s.Phases["to_first_check"] = s.Phases["prepare"] + s.Phases["checkout"] + s.Phases["setup"] + s.Phases["command"]
			phase("inventory", func() error { _, err := t.inventory(ctx); return err })
		}(i)
	}
	wg.Wait()
	beforeInspection := clock()
	if ctx.Err() == nil {
		if !verifyGroup(t, ledgers, samples) {
			rejectGroup(samples, "verification")
		}
		for i, l := range ledgers {
			if samples[i].Failed {
				continue
			}
			u, err := diskUsage(l.path)
			if err != nil {
				samples[i].Failed = true
				samples[i].Reason, samples[i].Error = "disk measurement", err.Error()
			} else {
				samples[i].Disk = &u
			}
		}
	}
	afterInspection := clock()
	// Cleanup must finish after cancellation to remove successfully acquired checkouts.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for i := range n {
		if !ledgers[i].completed {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			begin := clock()
			err := t.cleanupCheckout(cleanupCtx, &ledgers[i])
			samples[i].Phases["cleanup"] = int64(clock().Sub(begin))
			if err != nil {
				samples[i].Failed = true
				samples[i].Reason, samples[i].Error = "cleanup", err.Error()
			}
		}(i)
	}
	wg.Wait()
	end := clock()
	g := groupMetrics{Target: t.name, Concurrency: n, Round: t.round, Wall: int64(beforeInspection.Sub(start) + end.Sub(afterInspection)), Inspection: int64(afterInspection.Sub(beforeInspection)), LeakedRegistrations: []string{}}
	if ctx.Err() != nil {
		g.Failed = true
		rejectGroup(samples, "canceled")
	}
	for _, s := range samples {
		if s.Failed {
			g.Failed = true
		}
	}
	entries, err := t.inventory(cleanupCtx)
	if err != nil {
		return samples, g, err
	}
	for _, e := range entries {
		if utils.PathKey(e.Path) != utils.PathKey(f.Repo) {
			root := f.Root
			if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
				root = resolved
			}
			rel, e2 := filepath.Rel(root, e.Path)
			if e2 != nil {
				return samples, g, e2
			}
			g.LeakedRegistrations = append(g.LeakedRegistrations, filepath.ToSlash(rel))
		}
	}
	for _, p := range []string{filepath.Join(f.Repo, ".git", "worktrees"), dest, spares} {
		u, count, e := measure(p, true, func(path string) bool { return path == filepath.Join(spares, "bench-pool.lock") })
		if e != nil {
			return samples, g, e
		}
		g.LeftoverEntries += count
		g.Leftover.Apparent += u.Apparent
		if u.Allocated != nil {
			if g.Leftover.Allocated == nil {
				v := int64(0)
				g.Leftover.Allocated = &v
			}
			*g.Leftover.Allocated += *u.Allocated
		} else {
			g.Leftover.AllocationUnavailable = u.AllocationUnavailable
		}
	}
	if len(g.LeakedRegistrations) > 0 || g.LeftoverEntries > 0 || g.Leftover.Apparent > 0 || g.Leftover.Allocated != nil && *g.Leftover.Allocated > 0 {
		g.Failed = true
	}
	return samples, g, ctx.Err()
}

// verifyGroup checks the source and every sibling checkout that has not failed.
// Every check runs so one report covers the whole group.
func verifyGroup(t *target, ledgers []targetLedger, samples []sample) bool {
	ok := checkManifest(t.fixture.Repo, t.fixture.Manifest, "source") == nil
	for i, l := range ledgers {
		if !samples[i].Failed && checkManifest(l.path, t.fixture.Manifest, fmt.Sprintf("%s-%d-%d", t.name, t.round, i)) != nil {
			ok = false
		}
	}
	return ok
}

// rejectGroup fails every sample that has not already failed, keeping earlier reasons.
func rejectGroup(samples []sample, reason string) {
	for i := range samples {
		if !samples[i].Failed {
			samples[i].Failed = true
			samples[i].Reason = reason
		}
	}
}
