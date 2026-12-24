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
	before, beforeEntries, err := prepareGroup(ctx, t)
	if err != nil {
		return nil, groupMetrics{}, err
	}
	samples := make([]sample, n)
	ledgers := make([]targetLedger, n)
	var wg sync.WaitGroup
	var prepared sync.WaitGroup
	prepared.Add(n)
	start := clock()
	for i := range n {
		ledgers[i] = targetLedger{path: filepath.Join(dest, fmt.Sprintf("checkout-%d", i)), spare: filepath.Join(f.Root, "spares", fmt.Sprintf("spare-%d", i)), marker: fmt.Sprintf("bench-marker-%d", i), pool: "bench-pool.lock"}
		samples[i] = sample{Target: t.name, Concurrency: n, Path: ledgers[i].path, Phases: map[string]int64{}}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, l := &samples[i], &ledgers[i]
			var first, last time.Time
			phase := func(name string, fn func() error) bool {
				begin := clock()
				if first.IsZero() {
					first = begin
				}
				err := fn()
				last = clock()
				s.Phases[name] = int64(last.Sub(begin))
				if err != nil {
					s.Failed = true
					s.Reason, s.Error = name, err.Error()
					return false
				}
				return true
			}
			ok := t.name != "kwt-shared-warm" || phase("prepare", func() error { return t.prepare(ctx, l) })
			// Preparing queues on the pool lock. Without this wait the claims would
			// start one by one and hide what simultaneous claims cost.
			prepared.Done()
			if !ok {
				return
			}
			prepared.Wait()
			if !phase("checkout", func() error { return t.checkout(ctx, l) }) {
				return
			}
			if !phase("setup", func() error {
				errs := appworktree.CopyFilesWithGlob(filesystem.NewStandardFileSystem(), f.Repo, l.path, []string{"deps/**"}, appworktree.CopyProtection{})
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
			// Elapsed time, because the phases leave out the wait for other spares.
			s.Phases["to_first_check"] = int64(last.Sub(first))
			phase("inventory", func() error { _, err := t.inventory(ctx); return err })
		}(i)
	}
	wg.Wait()
	beforeInspection := clock()
	if ctx.Err() == nil {
		if !verifyGroup(t, ledgers, samples) || hasUnverifiedSibling(ledgers, samples) {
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
				recordCleanupFailure(&samples[i], err)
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
	if err := measureLeftovers(cleanupCtx, t, &g, before, beforeEntries); err != nil {
		g.Failed = true
		return samples, g, err
	}
	return samples, g, ctx.Err()
}

// measureLeftovers records what the group left registered or on disk. A failed
// measurement leaves g unmeasured, so the caller must fail the group.
func measureLeftovers(ctx context.Context, t *target, g *groupMetrics, before usage, beforeEntries int64) error {
	f := t.fixture
	entries, err := t.inventory(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if utils.PathKey(e.Path) != utils.PathKey(f.Repo) {
			root := f.Root
			if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
				root = resolved
			}
			rel, e2 := filepath.Rel(root, e.Path)
			if e2 != nil {
				return e2
			}
			g.LeakedRegistrations = append(g.LeakedRegistrations, filepath.ToSlash(rel))
		}
	}
	after, afterEntries, err := groupFootprint(f)
	if err != nil {
		return err
	}
	g.LeftoverEntries, g.Leftover = afterEntries-beforeEntries, after.plus(before, -1)
	g.LeftoverMeasured = true
	if len(g.LeakedRegistrations) > 0 || g.LeftoverEntries > 0 || g.Leftover.Apparent > 0 || g.Leftover.Allocated != nil && *g.Leftover.Allocated > 0 {
		g.Failed = true
	}
	return nil
}

// recordCleanupFailure retains the original failure while reporting cleanup errors.
func recordCleanupFailure(s *sample, err error) {
	if s.Failed {
		s.Error = fmt.Sprintf("%s; cleanup: %v", s.Error, err)
	} else {
		s.Failed, s.Reason, s.Error = true, "cleanup", err.Error()
	}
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

// hasUnverifiedSibling reports whether a failed sample's checkout was acquired,
// so verifyGroup skipped it and surviving samples cannot be trusted.
func hasUnverifiedSibling(ledgers []targetLedger, samples []sample) bool {
	for i, l := range ledgers {
		if l.completed && samples[i].Failed {
			return true
		}
	}
	return false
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

// prepareGroup creates the group's directories and measures the storage it
// starts from, so growth excludes fixture generation and earlier groups. An
// untimed inventory first lets kwt create its one-time repository lock files,
// which persist by design and are not left behind by the group.
func prepareGroup(ctx context.Context, t *target) (usage, int64, error) {
	for _, p := range []string{"dest", "spares"} {
		if err := os.MkdirAll(filepath.Join(t.fixture.Root, p), 0700); err != nil {
			return usage{}, 0, err
		}
	}
	if _, err := t.inventory(ctx); err != nil {
		return usage{}, 0, err
	}
	return groupFootprint(t.fixture)
}

// groupFootprint measures the storage a group can leave behind: everything in
// the repository's Git directory (objects, refs, registrations), the
// destinations and the spares. The shared pool lock is not a leftover.
func groupFootprint(f fixture) (usage, int64, error) {
	spares := filepath.Join(f.Root, "spares")
	total, entries := usage{}, int64(0)
	if allocationAvailable {
		zero := int64(0)
		total.Allocated = &zero
	}
	for _, p := range []string{filepath.Join(f.Repo, ".git"), filepath.Join(f.Root, "dest"), spares} {
		u, n, err := measure(p, true, func(path string) bool { return path == filepath.Join(spares, "bench-pool.lock") })
		if err != nil {
			return usage{}, 0, err
		}
		total, entries = total.plus(u, 1), entries+n
	}
	return total, entries, nil
}
