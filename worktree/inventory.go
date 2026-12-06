package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	Unreadable        bool             `json:"unreadable,omitempty"`
	UnreadableReason  string           `json:"unreadable_reason,omitempty"`
	Locked            bool             `json:"locked"`
	Prunable          bool             `json:"prunable"`
	LockedReason      string           `json:"locked_reason"`
	PrunableReason    string           `json:"prunable_reason"`
	GitDirError       string           `json:"git_dir_error"`
	CreatedAt         time.Time        `json:"created_at"`
	comparableKey     string
	registrationError error
}

func (e Entry) pathComparableKey() string {
	if e.comparableKey != "" {
		return e.comparableKey
	}
	if e.Unreadable {
		return lexicalPathKey(e.Path)
	}
	return comparableWorktreePath(e.Path)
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
	var incomplete *IncompleteInventoryError
	return errors.As(err, &incomplete)
}

type repoInventorySnapshot struct {
	raw      []gitworktree.PorcelainEntry
	excluded string
	main     string
	admin    adminSnapshot
}

// Inspect lists registrations without initializing identity files. Checkout
// backlinks are probed outside the repository lock so one stalled path cannot
// block other repository operations.
func (r *Repository) Inspect(ctx context.Context) (Inventory, error) {
	var snap repoInventorySnapshot
	if err := r.WithLock(ctx, func(s *Scope) error {
		var err error
		snap, err = s.snapshotInventory(ctx, true)
		return err
	}); err != nil {
		return Inventory{}, err
	}
	probes, err := r.probeInventoryCheckouts(ctx, snap)
	if err != nil {
		return Inventory{}, err
	}
	return r.buildInventory(snap, probes), nil
}

func (s *Scope) Inspect(ctx context.Context) (Inventory, error) { return s.inspect(ctx, true) }

// List initializes the selected identity policy while probing checkout
// backlinks outside the repository lock.
func (r *Repository) List(ctx context.Context, identity IdentityPolicy) ([]Entry, error) {
	if err := identity.validate(); err != nil {
		return nil, err
	}
	var snap repoInventorySnapshot
	if err := r.WithLock(ctx, func(s *Scope) error {
		var err error
		snap, err = s.snapshotInventory(ctx, false)
		return err
	}); err != nil {
		return nil, err
	}
	probes, err := r.probeInventoryCheckouts(ctx, snap)
	if err != nil {
		return nil, err
	}
	inventory := r.buildInventory(snap, probes)
	if identity.FileName == "" {
		return inventory.Entries, nil
	}
	needsInit, err := entriesNeedingIdentity(inventory.Entries, identity)
	if err != nil {
		return nil, err
	}
	if len(needsInit) == 0 {
		return inventory.Entries, nil
	}
	if err := r.WithLock(ctx, func(s *Scope) error {
		var initErr error
		inventory.Entries, initErr = s.initializeInventoryIdentities(ctx, inventory.Entries, needsInit, identity)
		return initErr
	}); err != nil {
		return nil, err
	}
	return inventory.Entries, nil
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
		return inventory.Entries, nil
	}
	needsInit, err := entriesNeedingIdentity(inventory.Entries, identity)
	if err != nil {
		return nil, err
	}
	if len(needsInit) == 0 {
		return inventory.Entries, nil
	}
	entries, err := s.initializeInventoryIdentities(ctx, inventory.Entries, needsInit, identity)
	if err != nil {
		return nil, err
	}
	return entries, nil
}

func entriesNeedingIdentity(entries []Entry, identity IdentityPolicy) ([]int, error) {
	var indices []int
	for i := range entries {
		e := &entries[i]
		// An unreadable worktree cannot be verified against repository mismatch,
		// so skip initializing a new identity without failing the repository.
		if e.Unreadable {
			continue
		}
		// inspect already validated kwt-generation for this snapshot.
		if identity.FileName == generationFileName && identity.Generate &&
			e.registrationError == nil && e.GenerationStatus == GenerationValid {
			continue
		}
		if e.registrationError != nil {
			return nil, &IncompleteInventoryError{
				Path: e.Path,
				Err:  fmt.Errorf("initialize worktree identity: %w", e.registrationError),
			}
		}
		indices = append(indices, i)
	}
	return indices, nil
}

func (s *Scope) initializeInventoryIdentities(
	ctx context.Context,
	entries []Entry,
	indices []int,
	identity IdentityPolicy,
) ([]Entry, error) {
	excluded, err := s.activeCreation()
	if err != nil {
		return nil, err
	}
	excludedKey := ""
	if excluded != "" {
		excludedKey = comparableWorktreePath(excluded)
	}
	stale := make(map[int]bool)
	for _, i := range indices {
		e := &entries[i]
		if excludedKey != "" && e.pathComparableKey() == excludedKey {
			stale[i] = true
			continue
		}
		if !s.verifyEntryAdminOwnership(*e) {
			stale[i] = true
			continue
		}
		value, err := s.ensureIdentityInDir(ctx, e.Path, e.GitDir, identity)
		if err != nil {
			return nil, &IncompleteInventoryError{
				Path: e.Path,
				Err:  fmt.Errorf("initialize worktree identity: %w", err),
			}
		}
		if identity.FileName == generationFileName {
			e.Generation = value
			e.GenerationStatus = GenerationValid
		}
	}
	if len(stale) == 0 {
		return entries, nil
	}
	filtered := make([]Entry, 0, len(entries)-len(stale))
	for i, e := range entries {
		if stale[i] {
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered, nil
}

func (s *Scope) verifyEntryAdminOwnership(e Entry) bool {
	if e.GitDir == "" {
		return false
	}
	if pathKey(e.GitDir) == pathKey(s.repo.commonDir) {
		return e.IsMain
	}
	registeredPath, ok, err := readWorktreeAdminBacklink(e.GitDir)
	if err != nil || !ok {
		return false
	}
	return lexicalPathKey(registeredPath) == lexicalPathKey(e.Path) ||
		comparableWorktreePath(registeredPath) == e.pathComparableKey()
}

func (s *Scope) inspect(ctx context.Context, expire bool) (Inventory, error) {
	snap, err := s.snapshotInventory(ctx, expire)
	if err != nil {
		return Inventory{}, err
	}
	probes, err := s.repo.probeInventoryCheckouts(ctx, snap)
	if err != nil {
		return Inventory{}, err
	}
	return s.repo.buildInventory(snap, probes), nil
}

type aliasProbeNeededError struct {
	candidates []string
}

func (e *aliasProbeNeededError) Error() string {
	return "worktree path requires alias resolution outside lock"
}

// inspectForPath probes only the checkout(s) matching targetPath so operations
// that hold the repository lock (such as worktree removal) never block on
// unrelated stalled worktrees.
func (s *Scope) inspectForPath(ctx context.Context, expire bool, targetPath string) (Inventory, error) {
	snap, err := s.snapshotInventory(ctx, expire)
	if err != nil {
		return Inventory{}, err
	}
	targetLex := lexicalPathKey(targetPath)
	targetKey := comparableWorktreePath(targetPath)
	targetBase := filepath.Base(targetPath)

	matchesExact := func(p string) bool {
		lex := lexicalPathKey(p)
		return lex == targetLex || lex == targetKey
	}
	matchesPreprobedAlias := func(p string) bool {
		if s.aliasProbes == nil {
			return false
		}
		probe, ok := s.aliasProbes[p]
		return ok && probe.comparableKey == targetKey
	}
	matchesSelected := func(p string) bool {
		return matchesExact(p) || matchesPreprobedAlias(p)
	}

	filteredRaw := make([]gitworktree.PorcelainEntry, 0, 1)
	for _, entry := range snap.raw {
		if entry.Bare {
			continue
		}
		if matchesSelected(entry.Path) {
			filteredRaw = append(filteredRaw, entry)
		}
	}
	matchedDirectly := len(filteredRaw) > 0
	if !matchedDirectly && s.aliasProbes == nil {
		if s.deferAliasProbe {
			candidates := make([]string, 0, 2)
			for _, entry := range snap.raw {
				if !entry.Bare && filepath.Base(entry.Path) == targetBase {
					candidates = append(candidates, entry.Path)
				}
			}
			for _, reg := range snap.admin.entries {
				if filepath.Base(reg.registeredWorktreePath) == targetBase {
					candidates = append(candidates, reg.registeredWorktreePath)
				}
			}
			if len(candidates) > 0 {
				return Inventory{}, &aliasProbeNeededError{candidates: candidates}
			}
		} else {
			for _, entry := range snap.raw {
				if !entry.Bare && filepath.Base(entry.Path) == targetBase {
					filteredRaw = append(filteredRaw, entry)
				}
			}
		}
	}

	useBaseFallback := !matchedDirectly && s.aliasProbes == nil
	filteredAdmin := snap.admin
	filteredAdmin.entries = make([]adminRegistration, 0, len(filteredRaw))
	for _, reg := range snap.admin.entries {
		if matchesSelected(reg.registeredWorktreePath) ||
			(useBaseFallback && filepath.Base(reg.registeredWorktreePath) == targetBase) {
			filteredAdmin.entries = append(filteredAdmin.entries, reg)
		}
	}

	targetSnap := repoInventorySnapshot{
		raw:      filteredRaw,
		excluded: snap.excluded,
		main:     snap.main,
		admin:    filteredAdmin,
	}
	paths := make([]string, 0, len(filteredRaw)+len(filteredAdmin.entries)+2)
	for _, entry := range filteredRaw {
		paths = append(paths, entry.Path)
	}
	for _, reg := range filteredAdmin.entries {
		paths = append(paths, reg.registeredWorktreePath)
	}
	if snap.excluded != "" && (matchesSelected(snap.excluded) || (useBaseFallback && filepath.Base(snap.excluded) == targetBase)) {
		paths = append(paths, snap.excluded)
	}
	if snap.main != "" && (matchesSelected(snap.main) || (useBaseFallback && filepath.Base(snap.main) == targetBase)) {
		paths = append(paths, snap.main)
	}
	probes, err := s.repo.probeCheckouts(ctx, paths)
	if err != nil {
		return Inventory{}, err
	}
	return s.repo.buildInventory(targetSnap, probes), nil
}

func (s *Scope) snapshotInventory(ctx context.Context, expire bool) (repoInventorySnapshot, error) {
	if err := s.check(ctx); err != nil {
		return repoInventorySnapshot{}, err
	}
	excluded, err := s.activeCreation()
	if err != nil {
		return repoInventorySnapshot{}, err
	}
	args := []string{"worktree", "list", "--porcelain"}
	if expire {
		args = append(args, "--expire", "now")
	}
	output, err := s.repo.run(ctx, s.repo.path, args...)
	if err != nil {
		return repoInventorySnapshot{}, fmt.Errorf("list worktrees: %w", err)
	}
	raw := gitworktree.ParsePorcelain(string(output))
	admin := s.repo.snapshotAdminRegistrations()
	main, err := s.repo.mainRootFromSnapshot(ctx, raw, admin)
	if err != nil {
		return repoInventorySnapshot{}, err
	}
	if len(raw) > 0 && !raw[0].Bare {
		raw[0].Path = main
	}
	return repoInventorySnapshot{
		raw:      raw,
		excluded: excluded,
		main:     main,
		admin:    admin,
	}, nil
}

func (r *Repository) probeInventoryCheckouts(
	ctx context.Context,
	snap repoInventorySnapshot,
) (map[string]checkoutProbe, error) {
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
	for _, reg := range snap.admin.entries {
		paths = append(paths, reg.registeredWorktreePath)
	}
	return r.probeCheckouts(ctx, paths)
}

func (r *Repository) buildInventory(
	snap repoInventorySnapshot,
	probes map[string]checkoutProbe,
) Inventory {
	excludedKey := ""
	if snap.excluded != "" {
		if probe, ok := probes[snap.excluded]; ok && probe.comparableKey != "" {
			excludedKey = probe.comparableKey
		} else {
			excludedKey = lexicalPathKey(snap.excluded)
		}
	}
	mainKey := ""
	if snap.main != "" {
		if probe, ok := probes[snap.main]; ok && probe.comparableKey != "" {
			mainKey = probe.comparableKey
		} else {
			mainKey = lexicalPathKey(snap.main)
		}
	}
	registrations := buildRegistrationIndexFromProbes(snap.admin, probes)
	inventory := Inventory{Entries: make([]Entry, 0, len(snap.raw))}
	complete := true
	for _, entry := range snap.raw {
		if entry.Bare {
			continue
		}
		probe, ok := probes[entry.Path]
		if !ok {
			probe = checkoutProbe{comparableKey: lexicalPathKey(entry.Path)}
		}
		entryComparableKey := probe.comparableKey
		if excludedKey != "" && entryComparableKey == excludedKey {
			continue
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
			comparableKey:    entryComparableKey,
		}
		if e.Branch == "" {
			e.Branch = "HEAD"
		}
		if probe.unreadable {
			complete = false
			e.Unreadable = true
			e.UnreadableReason = probe.reason
			e.Exists = false
			e.IsMain = mainKey != "" && entryComparableKey == mainKey
		} else if probe.exists {
			e.Exists = true
			e.CreatedAt = probe.modTime
			e.IsMain = mainKey != "" && entryComparableKey == mainKey
		} else {
			e.IsMain = mainKey != "" && (entryComparableKey == mainKey || lexicalPathKey(e.Path) == mainKey)
		}
		dir, err := registrations.resolveWithProbe(e.Path, probe)
		if err != nil {
			if e.Unreadable && e.IsMain && errors.Is(err, ErrWorktreeNotFound) {
				e.GitDir = r.commonDir
				if gen, ok := snap.admin.generations[r.commonDir]; ok {
					e.Generation, e.GenerationStatus = gen.value, gen.status
				} else {
					e.Generation, e.GenerationStatus = inspectGeneration(r.commonDir)
				}
			} else {
				e.GitDirError = err.Error()
				e.registrationError = err
			}
		} else {
			e.GitDir = dir
			if gen, ok := snap.admin.generations[dir]; ok {
				e.Generation, e.GenerationStatus = gen.value, gen.status
			} else {
				e.Generation, e.GenerationStatus = inspectGeneration(dir)
			}
		}
		inventory.Entries = append(inventory.Entries, e)
	}
	inventory.Complete = complete
	return inventory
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

func (r *Repository) mainRootFromSnapshot(
	ctx context.Context,
	entries []gitworktree.PorcelainEntry,
	admin adminSnapshot,
) (string, error) {
	if len(entries) == 0 {
		return "", nil
	}
	if entries[0].Bare {
		// Container-style repositories treat their main linked checkout as primary.
		if filepath.Base(r.commonDir) == ".bare" {
			anchor := filepath.Join(filepath.Dir(r.commonDir), "main")
			anchorKey := lexicalPathKey(anchor)
			anchorResolved := pathKey(anchor)
			for _, entry := range entries[1:] {
				if lexicalPathKey(entry.Path) == anchorKey ||
					(filepath.Base(entry.Path) == "main" && pathKey(entry.Path) == anchorResolved) {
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
		if !adminHasRegisteredPath(admin, root) {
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
		if dir, err := r.registration(path); err == nil && pathKey(dir) == pathKey(r.commonDir) {
			return path, nil
		}
		return "", fmt.Errorf("configured core.worktree does not name the main worktree for %s", r.commonDir)
	}
	return "", fmt.Errorf("main worktree path is unavailable for separate Git directory %s", r.commonDir)
}

func adminHasRegisteredPath(admin adminSnapshot, root string) bool {
	if admin.err != nil {
		return true
	}
	rootLexical := lexicalPathKey(root)
	rootResolved := pathKey(root)
	for _, entry := range admin.entries {
		if lexicalPathKey(entry.registeredWorktreePath) == rootLexical ||
			lexicalPathKey(entry.registeredWorktreePath) == rootResolved {
			return true
		}
	}
	return false
}

func (r *Repository) mainRoot(ctx context.Context, entries []gitworktree.PorcelainEntry) (string, error) {
	return r.mainRootFromSnapshot(ctx, entries, r.snapshotAdminRegistrations())
}

// HasExactWorktreeRoot requires a unique inventory entry at the selected path.
func HasExactWorktreeRoot(entries []Entry, path string) bool {
	count := 0
	for _, entry := range entries {
		if pathKey(entry.Path) == pathKey(path) {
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
		if dir, err := r.registration(root); err == nil && pathKey(dir) == pathKey(r.commonDir) {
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
