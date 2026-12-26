package git

import (
	"context"
	"errors"
	"os/exec"
	"strings"
)

// ExactBranch returns the branch that is checked out at path, with its name as
// Git stores it. It returns an empty branch for a detached HEAD.
func ExactBranch(ctx context.Context, path string) (string, error) {
	g := NewForInventory(ctx, path, nil)
	ref, err := g.RunWithContext(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	ref = strings.TrimSuffix(strings.TrimSuffix(ref, "\n"), "\r")
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok {
		return "", nil
	}
	return branch, nil
}
