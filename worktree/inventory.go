package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/fslink"
	gitworktree "go.kenn.io/kit/git/worktree"
)

// generationFileName is kwt's generation marker. Entry.Generation and
// RemovalConditions.Generation describe only this file; other applications
// select their own marker through IdentityPolicy.
const generationFileName = "kwt-generation"

// GenerationStatus describes a durable kwt generation without initializing it.
type GenerationStatus string

const (
	GenerationValid      GenerationStatus = "valid"
	GenerationMissing    GenerationStatus = "missing"
	GenerationInvalid    GenerationStatus = "invalid"
	GenerationUnreadable GenerationStatus = "unreadable"
)

// Entry is a read-only snapshot of one Git worktree record.
type Entry struct {
	CommonDir         string           `json:"common_dir"`
	Bare              bool             `json:"bare"`
	Detached          bool             `json:"detached"`
	Path              string           `json:"path"`
	Branch            string           `json:"branch"`
	Head              string           `json:"head"`
	Generation        string           `json:"generation"`
	GitDir            string           `json:"git_dir"`
	DotGitTarget      string           `json:"dot_git_target"`
	GenerationStatus  GenerationStatus `json:"generation_status"`
	IsMain            bool             `json:"is_main"`
	Exists            bool             `json:"exists"`
	Locked            bool             `json:"locked"`
	Prunable          bool             `json:"prunable"`
	LockedReason      string           `json:"locked_reason"`
	PrunableReason    string           `json:"prunable_reason"`
	GitDirError       string           `json:"git_dir_error"`
	Unreadable        bool             `json:"unreadable,omitempty"`
	UnreadableReason  string           `json:"unreadable_reason,omitempty"`
	CreatedAt         time.Time        `json:"created_at"`
	registrationError error

	// StaleGitDir names this repository's registration for Path when another
	// repository verifiably owns the checkout there. GitDir stays empty: the
	// checkout must never be used or removed through this repository.
	StaleGitDir string `json:"stale_git_dir,omitempty"`
	// StaleInside names a registered worktree of this repository that contains
	// Path. Removal refuses to delete that worktree only while StaleGitDir still
	// records the checkout inside it, so StaleGitDir must then be kept.
	StaleInside string `json:"stale_inside,omitempty"`
}

// Inventory reports whether all registered paths could be observed.
type Inventory struct {
	Entries  []Entry
	Complete bool
}

// IncompleteInventoryError prevents callers from replacing a complete snapshot
// with a partially observed repository.
type IncompleteInventoryError struct {
	Path string
	Err  error
}

func (e *IncompleteInventoryError) Error() string {
	return fmt.Sprintf("incomplete worktree inventory at %s: %v", e.Path, e.Err)
}
func (e *IncompleteInventoryError) Unwrap() error { return e.Err }

func IsIncompleteInventory(err error) bool {
	_, ok := errors.AsType[*IncompleteInventoryError](err)
	return ok
}

type generationSnapshot struct {
	value  string
	status GenerationStatus
}

type inventorySnapshot struct {
	raw            []gitworktree.PorcelainEntry
	excluded       string
	main           string
	admin          *adminSnapshot
	headContents   map[string]string
	generations    map[string]generationSnapshot
	packedRefsStat fileStamp
}

func captureGenerations(commonDir string, admin *adminSnapshot) map[string]generationSnapshot {
	gens := make(map[string]generationSnapshot, len(admin.entries)+1)
	value, status := inspectGeneration(commonDir)
	gens[commonDir] = generationSnapshot{value: value, status: status}
	for _, reg := range admin.entries {
		v, st := inspectGeneration(reg.adminDir)
		gens[reg.adminDir] = generationSnapshot{value: v, status: st}
	}
	return gens
}

type fileStamp struct {
	exists  bool
	size    int64
	modTime time.Time
}

func statFileStamp(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, size: info.Size(), modTime: info.ModTime()}
}

func readHeadFile(gitDir string) string {
	data, err := fslink.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func captureHeadContents(commonDir string, admin *adminSnapshot) map[string]string {
	heads := make(map[string]string, len(admin.entries)+1)
	heads[commonDir] = readHeadFile(commonDir)
	for _, reg := range admin.entries {
		heads[reg.adminDir] = readHeadFile(reg.adminDir)
	}
	return heads
}

func sameAdminSnapshot(left, right *adminSnapshot) bool {
	if left == nil || right == nil || len(left.entries) != len(right.entries) {
		return false
	}
	for i := range left.entries {
		if left.entries[i] != right.entries[i] {
			return false
		}
	}
	return true
}

func (s *Scope) snapshotStillCurrent(snap inventorySnapshot, entries []Entry) bool {
	excluded, err := s.activeCreation()
	if err != nil || lexicalProbeKey(excluded) != lexicalProbeKey(snap.excluded) {
		return false
	}
	freshAdmin := s.repo.buildAdminSnapshot()
	if freshAdmin.err != nil || !sameAdminSnapshot(snap.admin, freshAdmin) {
		return false
	}
	if statFileStamp(filepath.Join(s.repo.commonDir, "packed-refs")) != snap.packedRefsStat {
		return false
	}
	for gitDir, prevHead := range snap.headContents {
		if readHeadFile(gitDir) != prevHead {
			return false
		}
	}
	for _, e := range entries {
		if e.Unreadable || e.GitDir == "" {
			continue
		}
		headContent := readHeadFile(e.GitDir)
		if ref, isSymref := strings.CutPrefix(headContent, "ref: "); isSymref {
			ref = strings.TrimSpace(ref)
			loosePath := filepath.Join(s.repo.commonDir, filepath.FromSlash(ref))
			if data, readErr := fslink.ReadFile(loosePath); readErr == nil {
				if strings.TrimSpace(string(data)) != e.Head {
					return false
				}
			} else if !errors.Is(readErr, os.ErrNotExist) {
				return false
			}
		} else if headContent != e.Head {
			return false
		}
	}
	return true
}

func (snap inventorySnapshot) probePaths() []string {
	paths := make([]string, 0, len(snap.raw)+len(snap.admin.entries)+2)
	for _, entry := range snap.raw {
		if !entry.Bare {
			paths = append(paths, entry.Path)
		}
	}
	if snap.excluded != "" {
		paths = append(paths, snap.excluded)
	}
	if snap.main != "" {
		paths = append(paths, snap.main)
	}
	paths = append(paths, snap.admin.checkoutPaths()...)
	return paths
}

func sameInventorySnapshot(left, right inventorySnapshot) bool {
	if lexicalProbeKey(left.excluded) != lexicalProbeKey(right.excluded) ||
		lexicalProbeKey(left.main) != lexicalProbeKey(right.main) ||
		len(left.raw) != len(right.raw) ||
		len(left.admin.entries) != len(right.admin.entries) {
		return false
	}
	for i := range left.raw {
		if left.raw[i].Bare != right.raw[i].Bare ||
			left.raw[i].Path != right.raw[i].Path ||
			left.raw[i].Branch != right.raw[i].Branch ||
			left.raw[i].Head != right.raw[i].Head ||
			left.raw[i].Detached != right.raw[i].Detached {
			return false
		}
	}
	for i := range left.admin.entries {
		if left.admin.entries[i] != right.admin.entries[i] {
			return false
		}
	}
	return true
}

// Inspect lists registrations without initializing identity files.
// Checkout probes run outside the repository mutation lock so an inaccessible
// or hung checkout cannot block concurrent operations on healthy worktrees.
func (r *Repository) Inspect(ctx context.Context) (Inventory, error) {
	var snap inventorySnapshot
	if err := r.WithLock(ctx, func(s *Scope) error {
		var err error
		snap, err = s.snapshotInventory(ctx, true)
		return err
	}); err != nil {
		return Inventory{}, err
	}
	probes, err := r.probeCheckouts(ctx, snap.probePaths())
	if err != nil {
		return Inventory{}, err
	}
	return assembleInventory(ctx, r, snap, probes)
}

func (s *Scope) Inspect(ctx context.Context) (Inventory, error) { return s.inspect(ctx, true) }

// List initializes the selected identity policy while running checkout probes
// outside the repository mutation lock. If the repository's worktree list
// changes between the snapshot lock and the identity-write lock, List refreshes
// the snapshot before persisting identities so stale metadata is never paired
// with a recreated worktree. A linked registration whose path another repository
// now owns is omitted, so callers never receive that checkout as one of theirs;
// Inspect reports it through StaleGitDir. Any other mismatch fails the listing.
func (r *Repository) List(ctx context.Context, identity IdentityPolicy) ([]Entry, error) {
	if err := identity.validate(); err != nil {
		return nil, err
	}
	var snap inventorySnapshot
	if err := r.WithLock(ctx, func(s *Scope) error {
		var err error
		snap, err = s.snapshotInventory(ctx, false)
		return err
	}); err != nil {
		return nil, err
	}

	const maxAttempts = 3
	for attempt := range maxAttempts {
		probes, err := r.probeCheckouts(ctx, snap.probePaths())
		if err != nil {
			return nil, err
		}
		inventory, err := assembleInventory(ctx, r, snap, probes)
		if err != nil {
			return nil, err
		}
		if identity.FileName == "" {
			return confirmedEntries(inventory.Entries)
		}
		needsInit, regErrEntry := inspectIdentityInitNeeds(inventory.Entries, identity)
		if regErrEntry != nil {
			return nil, &IncompleteInventoryError{
				Path: regErrEntry.Path,
				Err:  fmt.Errorf("initialize worktree identity: %w", regErrEntry.registrationError),
			}
		}
		if !needsInit {
			return withoutReplaced(inventory.Entries), nil
		}

		var (
			resultEntries []Entry
			changedSnap   inventorySnapshot
			retryNeeded   bool
		)
		err = r.WithLock(ctx, func(s *Scope) error {
			if s.snapshotStillCurrent(snap, inventory.Entries) {
				if initErr := s.initializeIdentities(ctx, inventory.Entries, identity); initErr != nil {
					return initErr
				}
				resultEntries = withoutReplaced(inventory.Entries)
				return nil
			}
			freshSnap, snapErr := s.snapshotInventory(ctx, false)
			if snapErr != nil {
				return snapErr
			}
			if !sameInventorySnapshot(snap, freshSnap) {
				if attempt+1 < maxAttempts {
					changedSnap = freshSnap
					retryNeeded = true
					return nil
				}
				return errors.New("worktree inventory changed concurrently during identity initialization")
			}
			freshInventory, assembleErr := assembleInventory(ctx, r, freshSnap, probes)
			if assembleErr != nil {
				return assembleErr
			}
			if initErr := s.initializeIdentities(ctx, freshInventory.Entries, identity); initErr != nil {
				return initErr
			}
			resultEntries = withoutReplaced(freshInventory.Entries)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if retryNeeded {
			snap = changedSnap
			continue
		}
		return resultEntries, nil
	}
	return nil, errors.New("worktree inventory changed concurrently during identity initialization")
}

func (s *Scope) List(ctx context.Context, identity IdentityPolicy) ([]Entry, error) {
	if err := identity.validate(); err != nil {
		return nil, err
	}
	inventory, err := s.inspect(ctx, false)
	if err != nil {
		return nil, err
	}
	if identity.FileName == "" {
		return confirmedEntries(inventory.Entries)
	}
	if err := s.initializeIdentities(ctx, inventory.Entries, identity); err != nil {
		return nil, err
	}
	return withoutReplaced(inventory.Entries), nil
}

// confirmedEntries serves listings that initialize no identity. Those skip the
// registration checks, so it fails on a path whose owner is unconfirmed.
func confirmedEntries(entries []Entry) ([]Entry, error) {
	kept := withoutReplaced(entries)
	for _, e := range kept {
		if errors.Is(e.registrationError, ErrWorktreeRepositoryMismatch) {
			return nil, &IncompleteInventoryError{Path: e.Path, Err: e.registrationError}
		}
	}
	return kept, nil
}

func withoutReplaced(entries []Entry) []Entry {
	return slices.DeleteFunc(entries, func(e Entry) bool { return e.StaleGitDir != "" })
}

func inspectIdentityInitNeeds(entries []Entry, identity IdentityPolicy) (bool, *Entry) {
	needsInit := false
	for i := range entries {
		e := &entries[i]
		if e.Unreadable || e.StaleGitDir != "" {
			continue
		}
		if identity.FileName == generationFileName && identity.Generate &&
			e.registrationError == nil && e.GenerationStatus == GenerationValid {
			continue
		}
		if e.registrationError != nil {
			return false, e
		}
		needsInit = true
	}
	return needsInit, nil
}

func (s *Scope) initializeIdentities(ctx context.Context, entries []Entry, identity IdentityPolicy) error {
	for i := range entries {
		e := &entries[i]
		if e.Unreadable || e.StaleGitDir != "" {
			continue
		}
		// inspect already validated kwt-generation under this same scope lock.
		if identity.FileName == generationFileName && identity.Generate &&
			e.registrationError == nil && e.GenerationStatus == GenerationValid {
			continue
		}
		if e.registrationError != nil {
			return &IncompleteInventoryError{
				Path: e.Path,
				Err:  fmt.Errorf("initialize worktree identity: %w", e.registrationError),
			}
		}
		value, err := s.ensureIdentityInDir(ctx, e.Path, e.GitDir, identity)
		if err != nil {
			return &IncompleteInventoryError{Path: e.Path, Err: fmt.Errorf("initialize worktree identity: %w", err)}
		}
		if identity.FileName == generationFileName {
			e.Generation = value
			e.GenerationStatus = GenerationValid
		}
	}
	return nil
}

func (s *Scope) snapshotInventory(ctx context.Context, expire bool) (inventorySnapshot, error) {
	if err := s.check(ctx); err != nil {
		return inventorySnapshot{}, err
	}
	excluded, err := s.activeCreation()
	if err != nil {
		return inventorySnapshot{}, err
	}
	args := []string{"worktree", "list", "--porcelain"}
	if expire {
		args = append(args, "--expire", "now")
	}
	output, err := s.repo.run(ctx, s.repo.path, args...)
	if err != nil {
		return inventorySnapshot{}, fmt.Errorf("list worktrees: %w", err)
	}
	raw := gitworktree.ParsePorcelain(string(output))
	main, err := s.repo.mainRoot(ctx, raw)
	if err != nil {
		return inventorySnapshot{}, err
	}
	if len(raw) > 0 && !raw[0].Bare {
		raw[0].Path = main
	}
	admin := s.repo.buildAdminSnapshot()
	return inventorySnapshot{
		raw:            raw,
		excluded:       excluded,
		main:           main,
		admin:          admin,
		headContents:   captureHeadContents(s.repo.commonDir, admin),
		generations:    captureGenerations(s.repo.commonDir, admin),
		packedRefsStat: statFileStamp(filepath.Join(s.repo.commonDir, "packed-refs")),
	}, nil
}

func (s *Scope) inspect(ctx context.Context, expire bool) (Inventory, error) {
	snap, err := s.snapshotInventory(ctx, expire)
	if err != nil {
		return Inventory{}, err
	}
	probes, err := s.repo.probeCheckoutsFresh(ctx, snap.probePaths())
	if err != nil {
		return Inventory{}, err
	}
	return assembleInventory(ctx, s.repo, snap, probes)
}

func probeKeyFor(path string, probes map[string]checkoutProbe) string {
	if path == "" {
		return ""
	}
	lex := lexicalProbeKey(path)
	if p, ok := probes[lex]; ok && p.comparableKey != "" {
		return p.comparableKey
	}
	return lex
}

func assembleInventory(
	ctx context.Context,
	r *Repository,
	snap inventorySnapshot,
	probes map[string]checkoutProbe,
) (Inventory, error) {
	excludedKey := probeKeyFor(snap.excluded, probes)
	mainKey := probeKeyFor(snap.main, probes)

	inventory := Inventory{Entries: make([]Entry, 0, len(snap.raw))}
	hasUnreadable := false

	for _, entry := range snap.raw {
		if entry.Bare {
			continue
		}
		entryLex := lexicalProbeKey(entry.Path)
		probe, hasProbe := probes[entryLex]
		if !hasProbe {
			var err error
			probe, err = r.probeCheckout(ctx, entry.Path)
			if err != nil {
				return inventory, err
			}
			probes[entryLex] = probe
		}
		entryComparableKey := probe.comparableKey
		if entryComparableKey == "" {
			entryComparableKey = entryLex
		}
		if excludedKey != "" && entryComparableKey == excludedKey {
			continue
		}
		if probe.err != nil {
			return inventory, &IncompleteInventoryError{
				Path: entry.Path,
				Err:  fmt.Errorf("inspect worktree backlink: %w", probe.err),
			}
		}

		e := Entry{
			Path:             entry.Path,
			CommonDir:        r.commonDir,
			Branch:           entry.Branch,
			Head:             entry.Head,
			DotGitTarget:     probe.dotGitTarget,
			Detached:         entry.Detached,
			Locked:           entry.Locked,
			LockedReason:     entry.LockedReason,
			Prunable:         entry.Prunable,
			PrunableReason:   entry.PrunableReason,
			GenerationStatus: GenerationUnreadable,
			IsMain:           mainKey != "" && entryComparableKey == mainKey,
		}
		if e.Branch == "" {
			e.Branch = "HEAD"
		}
		if probe.unreadable {
			hasUnreadable = true
			e.Unreadable = true
			e.UnreadableReason = probe.unreadableReason
			if dir, regErr := snap.admin.resolveWithProbe(e.Path, probe, probes); regErr == nil {
				e.GitDir = dir
				if gen, ok := snap.generations[dir]; ok {
					e.Generation, e.GenerationStatus = gen.value, gen.status
				} else {
					e.Generation, e.GenerationStatus = inspectGeneration(dir)
				}
			}
			inventory.Entries = append(inventory.Entries, e)
			continue
		}

		e.Exists = probe.exists
		e.CreatedAt = probe.modTime

		dir, regErr := snap.admin.resolveWithProbe(e.Path, probe, probes)
		if regErr != nil {
			e.GitDirError = regErr.Error()
			e.registrationError = regErr
		} else {
			e.GitDir = dir
			if gen, ok := snap.generations[dir]; ok {
				e.Generation, e.GenerationStatus = gen.value, gen.status
			} else {
				e.Generation, e.GenerationStatus = inspectGeneration(dir)
			}
		}
		inventory.Entries = append(inventory.Entries, e)
	}
	inventory.Complete = !hasUnreadable
	if err := recordReplaced(ctx, r, snap.admin, inventory, probes); err != nil {
		return inventory, err
	}
	recordStaleContainers(inventory, probes)
	return inventory, nil
}

// recordReplaced marks linked registrations whose path another repository
// verifiably owns. An ownership check that stalls leaves the entry unmarked, so
// callers keep treating its mismatch as an error, which then names the stall.
func recordReplaced(
	ctx context.Context,
	r *Repository,
	admin *adminSnapshot,
	inventory Inventory,
	probes map[string]checkoutProbe,
) error {
	var mismatched []*Entry
	var paths []string
	for i := range inventory.Entries {
		e := &inventory.Entries[i]
		if !e.IsMain && errors.Is(e.registrationError, ErrWorktreeRepositoryMismatch) {
			mismatched = append(mismatched, e)
			paths = append(paths, e.Path)
		}
	}
	owners, err := r.probeOwnersFresh(ctx, paths)
	if err != nil {
		return err
	}
	for _, e := range mismatched {
		key := lexicalProbeKey(e.Path)
		if owner := owners[key]; owner.unreadable {
			e.UnreadableReason = owner.unreadableReason
			e.registrationError = fmt.Errorf("%w: could not check its owner: %s", e.registrationError, owner.unreadableReason)
			e.GitDirError = e.registrationError.Error()
			continue
		}
		e.StaleGitDir = admin.replacedRegistration(e.Path, probes[key], owners[key], probes)
	}
	return nil
}

// recordStaleContainers uses the same nesting test as rejectNestedWorktrees, so
// a record is marked when removal depends on it.
func recordStaleContainers(inventory Inventory, probes map[string]checkoutProbe) {
	for i := range inventory.Entries {
		stale := &inventory.Entries[i]
		if stale.StaleGitDir == "" {
			continue
		}
		key := probeKeyFor(stale.Path, probes)
		for _, container := range inventory.Entries {
			if keyInside(key, probeKeyFor(container.Path, probes)) {
				stale.StaleInside = filepath.FromSlash(container.Path)
				break
			}
		}
	}
}

func inspectGeneration(dir string) (string, GenerationStatus) {
	data, err := fslink.ReadFile(filepath.Join(dir, generationFileName))
	if os.IsNotExist(err) {
		return "", GenerationMissing
	}
	if err != nil {
		return "", GenerationUnreadable
	}
	generation := strings.TrimSpace(string(data))
	if ValidateWorktreeGeneration(generation) != nil {
		return generation, GenerationInvalid
	}
	return generation, GenerationValid
}

func (r *Repository) mainRoot(ctx context.Context, entries []gitworktree.PorcelainEntry) (string, error) {
	if len(entries) == 0 {
		return "", nil
	}
	if entries[0].Bare {
		// Container-style repositories treat their main linked checkout as primary.
		if filepath.Base(r.commonDir) == ".bare" {
			anchor := filepath.Join(filepath.Dir(r.commonDir), "main")
			for _, entry := range entries[1:] {
				if pathKey(entry.Path) == pathKey(anchor) {
					return entry.Path, nil
				}
			}
		}
		return entries[0].Path, nil
	}
	dir, err := r.run(ctx, r.path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	if pathKey(r.path) != pathKey(r.commonDir) && pathKey(strings.TrimSpace(string(dir))) == pathKey(r.commonDir) {
		root, err := r.run(ctx, r.path, "rev-parse", "--show-toplevel")
		return strings.TrimSpace(string(root)), err
	}
	if filepath.Base(r.commonDir) == ".git" {
		root := filepath.Dir(r.commonDir)
		if info, statErr := os.Lstat(r.commonDir); statErr == nil && info.IsDir() {
			return root, nil
		}
		if dir, err := r.registration(ctx, root); err == nil && pathKey(dir) == pathKey(r.commonDir) {
			return root, nil
		}
	}
	if pathKey(entries[0].Path) != pathKey(r.commonDir) {
		return entries[0].Path, nil
	}
	root, err := r.run(ctx, r.path, "config", "--path", "--get", "core.worktree")
	if err == nil && strings.TrimSpace(string(root)) != "" {
		path := strings.TrimSpace(string(root))
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.commonDir, path)
		}
		if dir, err := r.registration(ctx, path); err == nil && pathKey(dir) == pathKey(r.commonDir) {
			return path, nil
		}
		return "", fmt.Errorf("configured core.worktree does not name the main worktree for %s", r.commonDir)
	}
	return "", fmt.Errorf("main worktree path is unavailable for separate Git directory %s", r.commonDir)
}

// HasExactWorktreeRoot requires a unique inventory entry at the selected path.
func HasExactWorktreeRoot(entries []Entry, path string) bool {
	targetKey := pathKey(path)
	count := 0
	for _, entry := range entries {
		if pathKey(entry.Path) == targetKey {
			count++
		}
	}
	return count == 1
}

// PrimaryPath resolves the repository's primary checkout without creating
// identities or taking a mutation lock. It is an advisory path lookup, including
// when application policy needs it while a Scope is already held. A bare
// repository returns its bare root, or the main checkout beside a
// conventional .bare control directory. A Git directory named .git always
// reports its parent, even when the repository is bare: Git's own worktree
// list names that parent, and kwt registers and matches projects by it.
func (r *Repository) PrimaryPath(ctx context.Context) (string, error) {
	dir, err := r.run(ctx, r.path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	if pathKey(r.path) != pathKey(r.commonDir) && pathKey(strings.TrimSpace(string(dir))) == pathKey(r.commonDir) && !r.bare {
		root, err := r.run(ctx, r.path, "rev-parse", "--show-toplevel")
		return strings.TrimSpace(string(root)), err
	}
	if filepath.Base(r.commonDir) == ".git" {
		root := filepath.Dir(r.commonDir)
		if dir, err := r.registration(ctx, root); err == nil && pathKey(dir) == pathKey(r.commonDir) {
			return root, nil
		}
	}
	out, err := r.run(ctx, r.path, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	primary, err := r.mainRoot(ctx, gitworktree.ParsePorcelain(string(out)))
	if err == nil && primary == "" {
		err = fmt.Errorf("primary worktree path is unavailable for %s", r.commonDir)
	}
	return primary, err
}
