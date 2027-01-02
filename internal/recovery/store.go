// Package recovery manages same-filesystem trash recovery for removed worktrees.
package recovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kwt/internal/duration"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

const (
	manifestVersion    = 1
	maxManifestBytes   = 1 << 20 // 1 MiB
	pinRefPrefix       = "refs/kwt/trash/"
	DefaultRetention   = 14 * 24 * time.Hour
	defaultTrashSubdir = "trash"
)

var (
	ErrNotFound     = errors.New("trash entry not found")
	ErrTargetExists = errors.New("target path already exists")
	ErrInProgress   = errors.New("trash entry move is in progress")
)

// LoadFailure records a manifest file that could not be loaded during listing.
type LoadFailure struct {
	ID  string
	Err error
}

// Manifest describes a worktree moved into same-filesystem trash.
type Manifest struct {
	Version                int                     `json:"version"`
	ID                     string                  `json:"id"`
	Pending                bool                    `json:"pending,omitempty"`
	CreatedAt              time.Time               `json:"created_at"`
	ExpiresAt              time.Time               `json:"expires_at"`
	RepositoryRoot         string                  `json:"repository_root"`
	CommonDir              string                  `json:"common_dir"`
	OriginalPath           string                  `json:"original_path"`
	OriginalGitDir         string                  `json:"original_git_dir"`
	Branch                 string                  `json:"branch,omitempty"`
	HeadCommit             string                  `json:"head_commit,omitempty"`
	Detached               bool                    `json:"detached,omitempty"`
	TrashCheckoutPath      string                  `json:"trash_checkout_path"`
	TrashGitDirPath        string                  `json:"trash_git_dir_path"`
	PinRef                 string                  `json:"pin_ref,omitempty"`
	PinOID                 string                  `json:"pin_oid,omitempty"`
	HasSubmodules          bool                    `json:"has_submodules,omitempty"`
	RegistryRepository     string                  `json:"registry_repository,omitempty"`
	UnreviewedRemoteSource bool                    `json:"unreviewed_remote_source,omitempty"`
	ProvenanceKey          string                  `json:"provenance_key,omitempty"`
	Provenance             *pullrequest.Provenance `json:"provenance,omitempty"`
	BranchRemote           string                  `json:"branch_remote,omitempty"`
	BranchMerge            string                  `json:"branch_merge,omitempty"`
	BranchPushRemote       string                  `json:"branch_push_remote,omitempty"`
	BranchStartCommit      string                  `json:"branch_start_commit,omitempty"`
}

// ParseRetention parses a recovery retention duration (defaulting to DefaultRetention when empty).
func ParseRetention(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultRetention, nil
	}
	return duration.Parse(raw)
}

// EffectiveRetention returns the configured retention duration, falling back to DefaultRetention.
func EffectiveRetention(cfg *models.Config) time.Duration {
	if cfg == nil {
		return DefaultRetention
	}
	d, err := ParseRetention(cfg.Recovery.Retention)
	if err != nil || d <= 0 {
		return DefaultRetention
	}
	return d
}

// FormatRetention formats a positive retention duration concisely (e.g. "14d").
func FormatRetention(d time.Duration) string {
	if d <= 0 {
		d = DefaultRetention
	}
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	return d.String()
}

// CaptureProvenance reads pull-requests.json and returns the matching
// provenance record for the worktree being removed. Missing stores or records
// return ("", nil, nil); unreadable or corrupt stores return an error so
// removal does not silently lose PR protections.
func CaptureProvenance(ctx context.Context, home, wtPath, generation string) (string, *pullrequest.Provenance, error) {
	provStore := pullrequest.NewFileStore(filepath.Join(home, "pull-requests.json"))
	var (
		capturedKey string
		captured    *pullrequest.Provenance
	)
	if err := provStore.View(ctx, func(records map[string]pullrequest.Provenance) error {
		for k, rec := range records {
			if generation != "" && rec.Workspace.Generation != "" {
				if rec.Workspace.Generation != generation {
					continue
				}
				cp := rec
				capturedKey = k
				captured = &cp
				return nil
			}
			if rec.Workspace.Generation == "" && utils.PathKey(rec.Workspace.Path) == utils.PathKey(wtPath) {
				cp := rec
				capturedKey = k
				captured = &cp
				return nil
			}
		}
		return nil
	}); err != nil {
		return "", nil, fmt.Errorf("read pull-request provenance before removal: %w", err)
	}
	return capturedKey, captured, nil
}

// NewTrashOptions generates a fresh trash ID and Git pin ref name.
func NewTrashOptions(now time.Time) (*shared.TrashOptions, error) {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("generate trash ID: %w", err)
	}
	id := fmt.Sprintf("%s-%s", now.UTC().Format("20060102-150405"), hex.EncodeToString(buf))
	return &shared.TrashOptions{
		ID:     id,
		PinRef: pinRefPrefix + id,
	}, nil
}

// ManifestFromTrash builds a Manifest from a completed worktree trash move.
func ManifestFromTrash(
	now time.Time,
	retention time.Duration,
	repoRoot string,
	originalPath string,
	res *shared.TrashResult,
) Manifest {
	if retention <= 0 {
		retention = DefaultRetention
	}
	created := now.UTC()
	return Manifest{
		Version:           manifestVersion,
		ID:                res.ID,
		CreatedAt:         created,
		ExpiresAt:         created.Add(retention),
		RepositoryRoot:    repoRoot,
		CommonDir:         res.CommonDir,
		OriginalPath:      originalPath,
		OriginalGitDir:    res.OriginalGitDir,
		Branch:            res.Branch,
		HeadCommit:        res.Head,
		Detached:          res.Detached,
		TrashCheckoutPath: res.CheckoutPath,
		TrashGitDirPath:   res.GitDirPath,
		PinRef:            res.PinRef,
		PinOID:            res.PinOID,
		HasSubmodules:     res.HasSubmodules,
		BranchRemote:      res.BranchRemote,
		BranchMerge:       res.BranchMerge,
		BranchPushRemote:  res.BranchPushRemote,
		BranchStartCommit: res.BranchStartCommit,
	}
}

// Store persists trash manifests under $KWT_HOME/trash.
type Store struct {
	dir string
}

// OpenStore opens the trash manifest store under home.
func OpenStore(home string) *Store {
	return &Store{dir: filepath.Join(home, defaultTrashSubdir)}
}

// Dir returns the store's manifest directory path.
func (s *Store) Dir() string {
	return s.dir
}

// CheckWritable verifies that the trash manifest directory is writable (or can
// be created inside its parent directory) without leaving behind an empty trash
// directory if the subsequent removal is refused before moving anything.
func (s *Store) CheckWritable() error {
	probeDir := s.dir
	info, err := os.Lstat(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		parent := filepath.Dir(s.dir)
		pInfo, pErr := os.Lstat(parent)
		if pErr != nil {
			if errors.Is(pErr, os.ErrNotExist) {
				// Parent does not exist yet; defer creation until Record.
				return nil
			}
			return fmt.Errorf("stat trash parent directory %s: %w", parent, pErr)
		}
		if pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
			return fmt.Errorf("trash parent directory %s is not a real directory", parent)
		}
		probeDir = parent
	} else if err != nil {
		return fmt.Errorf("stat trash manifest directory: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("trash manifest directory %s is not a real directory", s.dir)
	}

	tmp, err := os.CreateTemp(probeDir, ".kwt-trash-probe-*.tmp")
	if err != nil {
		return fmt.Errorf("trash manifest directory %s is not writable: %w", probeDir, err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(tmpPath)
	return nil
}

// withLock serializes destructive trash operations (Delete and Restore) across
// processes so background expiry cannot race with an in-progress Restore.
func (s *Store) withLock(ctx context.Context, fn func() error) (resultErr error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create trash lock directory: %w", err)
	}
	info, err := os.Lstat(s.dir)
	if err != nil {
		return fmt.Errorf("stat trash directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("trash directory %s is not a real directory", s.dir)
	}
	lockPath := filepath.Join(s.dir, ".trash.lock")
	if lockInfo, statErr := os.Lstat(lockPath); statErr == nil {
		if lockInfo.Mode()&os.ModeSymlink != 0 || !lockInfo.Mode().IsRegular() {
			return fmt.Errorf("trash lock %s is not a regular file", lockPath)
		}
	}
	fl := flock.New(lockPath, flock.SetPermissions(0o600))
	locked, err := fl.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil {
		return fmt.Errorf("acquire trash store lock: %w", err)
	}
	if !locked {
		return errors.New("could not acquire trash store lock")
	}
	defer func() {
		if unlockErr := fl.Unlock(); unlockErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("release trash store lock: %w", unlockErr))
		}
	}()
	return fn()
}

// Record atomically writes a trash manifest to disk.
func (s *Store) Record(manifest Manifest) error {
	if err := validateID(manifest.ID); err != nil {
		return err
	}
	if manifest.Version == 0 {
		manifest.Version = manifestVersion
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("create trash manifest directory: %w", err)
	}
	info, err := os.Lstat(s.dir)
	if err != nil {
		return fmt.Errorf("stat trash manifest directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("trash manifest directory %s is not a real directory", s.dir)
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("encode trash manifest: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxManifestBytes {
		return fmt.Errorf("trash manifest exceeds %d bytes", maxManifestBytes)
	}

	tmp, err := os.CreateTemp(s.dir, manifest.ID+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp trash manifest: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp trash manifest: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp trash manifest: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp trash manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp trash manifest: %w", err)
	}
	dest := filepath.Join(s.dir, manifest.ID+".json")
	if err := os.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("commit trash manifest: %w", err)
	}
	cleanupTmp = false
	return nil
}

// BeginMove acquires a non-blocking per-entry lock preventing concurrent
// Delete, Prune, or Restore from consuming this entry while its checkout and
// Git administrative directory are mid-move. The returned release function is
// idempotent and safe to defer.
func (s *Store) BeginMove(id string) (func(), error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("create trash manifest directory: %w", err)
	}
	info, err := os.Lstat(s.dir)
	if err != nil {
		return nil, fmt.Errorf("stat trash manifest directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("trash manifest directory %s is not a real directory", s.dir)
	}
	lockPath := filepath.Join(s.dir, id+".inprogress")
	fl := flock.New(lockPath, flock.SetPermissions(0o600))
	locked, err := fl.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquire trash move guard %s: %w", id, err)
	}
	if !locked {
		return nil, ErrInProgress
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = fl.Unlock()
			_ = os.Remove(lockPath)
		})
	}, nil
}

// isMoveInProgress reports whether another process currently holds the
// in-progress move guard for id. It never blocks, preventing lock-order
// deadlocks with callers holding the repository lock.
func (s *Store) isMoveInProgress(id string) bool {
	if validateID(id) != nil {
		return false
	}
	lockPath := filepath.Join(s.dir, id+".inprogress")
	if _, err := os.Lstat(lockPath); err != nil {
		return false
	}
	fl := flock.New(lockPath, flock.SetPermissions(0o600))
	locked, err := fl.TryLock()
	if err != nil {
		return true
	}
	if !locked {
		return true
	}
	_ = fl.Unlock()
	return false
}

// RemoveManifest removes only the manifest file for id (used to clean up a
// pre-written manifest when a trash move is rolled back before moving files).
func (s *Store) RemoveManifest(id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(s.dir, id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Load reads and validates a single trash manifest by ID.
func (s *Store) Load(id string) (Manifest, error) {
	if err := validateID(id); err != nil {
		return Manifest{}, err
	}
	path := filepath.Join(s.dir, id+".json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Manifest{}, ErrNotFound
	}
	if err != nil {
		return Manifest{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return Manifest{}, fmt.Errorf("trash manifest %s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{}, ErrNotFound
		}
		return Manifest{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return Manifest{}, err
	}
	if len(data) > maxManifestBytes {
		return Manifest{}, fmt.Errorf("trash manifest %s exceeds size limit", id)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("decode trash manifest %s: %w", id, err)
	}
	if m.Version != manifestVersion || m.ID != id {
		return Manifest{}, fmt.Errorf("invalid trash manifest %s", id)
	}
	return m, nil
}

// List returns all recorded trash manifests sorted newest first.
func (s *Store) List() ([]Manifest, error) {
	manifests, _, err := s.ListWithErrors()
	return manifests, err
}

// ListWithErrors returns all valid non-in-progress trash manifests sorted
// newest first along with any manifest files that failed to load. Concurrent
// deletions (ErrNotFound) and active in-progress moves are omitted silently.
func (s *Store) ListWithErrors() ([]Manifest, []LoadFailure, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var (
		manifests []Manifest
		failures  []LoadFailure
	)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		m, err := s.Load(id)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			failures = append(failures, LoadFailure{ID: id, Err: err})
			continue
		}
		if m.Pending && s.isMoveInProgress(m.ID) {
			continue
		}
		manifests = append(manifests, m)
	}
	sort.Slice(manifests, func(i, j int) bool {
		if !manifests[i].CreatedAt.Equal(manifests[j].CreatedAt) {
			return manifests[i].CreatedAt.After(manifests[j].CreatedAt)
		}
		return manifests[i].ID > manifests[j].ID
	})
	return manifests, failures, nil
}

// Delete permanently removes a trash entry's checkout, administrative gitdir,
// Git pin ref, and manifest. The manifest is deleted only after disk and Git
// ref cleanup succeed so failed cleanup can be retried.
func (s *Store) Delete(ctx context.Context, id string, protectedNames []string) error {
	return s.withLock(ctx, func() error {
		return s.deleteLocked(ctx, id, protectedNames)
	})
}

func (s *Store) deleteLocked(ctx context.Context, id string, protectedNames []string) error {
	if s.isMoveInProgress(id) {
		return ErrInProgress
	}
	m, err := s.Load(id)
	if err != nil {
		return err
	}
	if err := removeExpectedTrashDir(m.TrashCheckoutPath, m.ID, "checkout"); err != nil {
		return fmt.Errorf("remove trashed checkout: %w", err)
	}
	if err := removeExpectedTrashDir(m.TrashGitDirPath, m.ID, "gitdir"); err != nil {
		return fmt.Errorf("remove trashed gitdir: %w", err)
	}
	// Clean up now-empty parent directories (<commonDir>/kwt-trash/<id> or <parent>/.kwt-trash/<id>).
	removeEmptyTrashParent(m.TrashCheckoutPath, m.ID)
	removeEmptyTrashParent(m.TrashGitDirPath, m.ID)

	pinOID := m.PinOID
	if pinOID == "" {
		pinOID = m.HeadCommit
	}
	if err := deletePinRef(ctx, m.CommonDir, m.PinRef, pinOID, protectedNames); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove trash manifest %s: %w", id, err)
	}
	_ = os.Remove(filepath.Join(s.dir, id+".inprogress"))
	return nil
}

// PruneOptions selects which trash entries Prune deletes.
type PruneOptions struct {
	Now            time.Time
	All            bool
	OlderThan      time.Duration
	ExpiredOnly    bool
	DryRun         bool
	ProtectedNames []string
}

// PruneResult summarizes a trash prune run.
type PruneResult struct {
	Deleted []string `json:"deleted,omitempty"`
	Kept    int      `json:"kept"`
	Failed  []string `json:"failed,omitempty"`
}

// Prune deletes matching trash entries.
func (s *Store) Prune(ctx context.Context, opts PruneOptions) (PruneResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	manifests, loadFailures, err := s.ListWithErrors()
	if err != nil {
		return PruneResult{}, err
	}
	var res PruneResult
	var firstErr error
	for _, lf := range loadFailures {
		res.Failed = append(res.Failed, fmt.Sprintf("%s: %v", lf.ID, lf.Err))
		if firstErr == nil {
			firstErr = lf.Err
		}
	}
	for _, m := range manifests {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		match := false
		switch {
		case opts.All:
			match = true
		case opts.OlderThan > 0:
			match = now.Sub(m.CreatedAt) >= opts.OlderThan
		default:
			// Default / ExpiredOnly: remove entries past their ExpiresAt deadline.
			match = !m.ExpiresAt.IsZero() && !now.Before(m.ExpiresAt)
		}
		if !match {
			res.Kept++
			continue
		}
		if opts.DryRun {
			res.Deleted = append(res.Deleted, m.ID)
			continue
		}
		if err := s.Delete(ctx, m.ID, opts.ProtectedNames); err != nil {
			if errors.Is(err, ErrInProgress) {
				res.Kept++
				continue
			}
			res.Failed = append(res.Failed, fmt.Sprintf("%s: %v", m.ID, err))
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		res.Deleted = append(res.Deleted, m.ID)
	}
	return res, firstErr
}

// PruneExpiredBestEffort opportunistically removes expired trash entries
// without failing the caller's primary operation.
func (s *Store) PruneExpiredBestEffort(ctx context.Context, protectedNames []string) {
	_, _ = s.Prune(ctx, PruneOptions{
		Now:            time.Now(),
		ExpiredOnly:    true,
		ProtectedNames: protectedNames,
	})
}

func deletePinRef(ctx context.Context, commonDir, pinRef, expectedOID string, protectedNames []string) error {
	if pinRef == "" {
		return nil
	}
	if !strings.HasPrefix(pinRef, pinRefPrefix) {
		return fmt.Errorf("refuse to delete unexpected ref %q", pinRef)
	}
	if commonDir == "" {
		return nil
	}
	if _, err := os.Stat(commonDir); errors.Is(err, os.ErrNotExist) {
		// Original repository is gone; nothing to unpin.
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect repository common dir %s: %w", commonDir, err)
	}

	g := git.NewForInventory(ctx, commonDir, protectedNames)
	// Use for-each-ref so absence (exit 0, empty stdout) is unambiguously
	// distinguished from Git or context cancellation failures.
	out, err := g.RunWithContext(ctx, "--git-dir="+commonDir, "for-each-ref", "--format=%(objectname)", pinRef)
	if err != nil {
		return fmt.Errorf("check trash pin ref %s: %w", pinRef, err)
	}
	currentOID := strings.TrimSpace(out)
	if currentOID == "" {
		return nil
	}
	args := []string{"--git-dir=" + commonDir, "-c", "core.hooksPath=/dev/null", "update-ref", "-d", pinRef}
	if expectedOID != "" {
		args = append(args, expectedOID)
	}
	if _, err := g.RunWithContext(ctx, args...); err != nil {
		return fmt.Errorf("delete trash pin ref %s: %w", pinRef, err)
	}
	return nil
}

// removeExpectedTrashDir safely deletes a trashed checkout or gitdir using
// no-follow rooted handles and owner-write chmod for read-only subtrees (such
// as Go module caches with 0555 directories).
func removeExpectedTrashDir(targetPath, id, leaf string) error {
	if targetPath == "" {
		return nil
	}
	clean := filepath.Clean(targetPath)
	if filepath.Base(clean) != leaf {
		return fmt.Errorf("unexpected trash leaf path %s", clean)
	}
	entryDir := filepath.Dir(clean)
	if filepath.Base(entryDir) != id {
		return fmt.Errorf("unexpected trash entry directory %s", entryDir)
	}
	trashBase := filepath.Dir(entryDir)
	baseName := filepath.Base(trashBase)
	if baseName != "kwt-trash" && baseName != ".kwt-trash" {
		return fmt.Errorf("unexpected trash root directory %s", trashBase)
	}

	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refuse to remove symlink at trash path %s", clean)
	}
	if !info.IsDir() {
		return fmt.Errorf("refuse to remove non-directory at trash path %s", clean)
	}

	trashBaseInfo, err := os.Lstat(trashBase)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if trashBaseInfo.Mode()&os.ModeSymlink != 0 || !trashBaseInfo.IsDir() {
		return fmt.Errorf("refuse to traverse non-directory trash root %s", trashBase)
	}
	baseRoot, err := os.OpenRoot(trashBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer baseRoot.Close()

	parentRoot, err := fslink.OpenRootNoFollow(baseRoot, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer parentRoot.Close()

	// Verify target identity through the rooted handle before mutating permissions.
	rootStat, err := parentRoot.Lstat(leaf)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, rootStat) || rootStat.Mode()&os.ModeSymlink != 0 || !rootStat.IsDir() {
		return fmt.Errorf("trash directory %s changed before deletion", clean)
	}

	// Ensure all nested directories are owner-writable so 0555 caches can be removed.
	if err := makeTreeWritable(parentRoot, leaf); err != nil {
		return err
	}
	// Re-verify identity immediately before RemoveAll.
	finalStat, err := parentRoot.Lstat(leaf)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, finalStat) {
		return fmt.Errorf("trash directory %s was replaced before deletion", clean)
	}
	return parentRoot.RemoveAll(leaf)
}

func makeTreeWritable(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if !info.IsDir() {
		// On Unix, removing a read-only file only requires write permission on
		// its parent directory; avoid chmodding files so external hard links
		// keep their original permissions.
		if runtime.GOOS == "windows" && info.Mode().Perm()&0o200 == 0 {
			_ = root.Chmod(rel, info.Mode().Perm()|0o200)
		}
		return nil
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		if err := root.Chmod(rel, info.Mode().Perm()|0o700); err != nil {
			return err
		}
	}
	sub, err := root.OpenRoot(rel)
	if err != nil {
		return err
	}
	defer sub.Close()
	dir, err := sub.Open(".")
	if err != nil {
		return err
	}
	entries, readErr := dir.ReadDir(-1)
	_ = dir.Close()
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return readErr
	}
	for _, entry := range entries {
		if err := makeTreeWritable(sub, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func removeEmptyTrashParent(targetPath, id string) {
	if targetPath == "" {
		return
	}
	entryDir := filepath.Dir(filepath.Clean(targetPath))
	if filepath.Base(entryDir) != id {
		return
	}
	_ = os.Remove(entryDir)
}

func validateID(id string) error {
	if id == "" || id == "." || id == ".." {
		return errors.New("trash ID must not be empty")
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return fmt.Errorf("invalid trash ID %q", id)
	}
	return nil
}

func isSamePath(a, b string) bool {
	return utils.PathKey(a) == utils.PathKey(b)
}
