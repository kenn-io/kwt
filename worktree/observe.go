package worktree

import "context"

// WorktreeObservation describes a primary or linked checkout at the instant
// it was inspected. It does not authorize a later mutation.
type WorktreeObservation struct {
	CommonDir, GitDir, Generation string
	GenerationStatus              GenerationStatus
	Live                          bool
}

// ObserveWorktree verifies an exact checkout without acquiring a mutation lock
// or initializing its generation. A missing generation is a valid observation.
func (r *Repository) ObserveWorktree(ctx context.Context, path string) (WorktreeObservation, error) {
	reg, err := r.ObserveRegistration(ctx, path, "")
	if err != nil || !reg.Exists || reg.Symlink {
		return WorktreeObservation{}, err
	}
	if reg.GitDir == "" {
		// The primary checkout has no linked registration. Verify both the
		// worktree root and its administrative directory against this repo.
		dirs, err := r.withEnglishErrors().revParseAbsolute(ctx, path, "--show-toplevel", "--git-dir", "--git-common-dir")
		if IsCheckoutAbsent(err) {
			return WorktreeObservation{}, nil
		}
		if err != nil {
			return WorktreeObservation{}, err
		}
		if pathKey(dirs[0]) != pathKey(path) || pathKey(dirs[1]) != pathKey(r.commonDir) || pathKey(dirs[2]) != pathKey(r.commonDir) {
			return WorktreeObservation{}, nil
		}
		reg.GitDir = r.commonDir
	} else if !reg.Live {
		return WorktreeObservation{}, nil
	}
	generation, state := inspectGeneration(reg.GitDir)
	return WorktreeObservation{CommonDir: r.commonDir, GitDir: reg.GitDir, Live: true, Generation: generation, GenerationStatus: state}, nil
}
