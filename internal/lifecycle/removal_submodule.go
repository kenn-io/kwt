package lifecycle

import (
	"regexp"
	"strings"
)

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_./@+-]+$`)

// isSubmoduleRefusal recognizes Git's own refusal, which has no typed error.
func isSubmoduleRefusal(err error) bool {
	return strings.Contains(err.Error(), "working trees containing submodules cannot be")
}

// submoduleRemovalMessage names the command that removes a worktree with
// initialized submodules. Git refuses those before it checks for local changes,
// so the message warns about them. It is short because the dashboard cuts long
// lines.
func submoduleRemovalMessage(result RemovalResult) string {
	target := result.Branch
	if target == "" || target == "HEAD" {
		target = result.Path
	}
	if !plainShellWord.MatchString(target) {
		target = "'" + strings.ReplaceAll(target, "'", `'\''`) + "'"
	}
	return "worktree has submodules; delete it and any local changes with: kwt remove -f " + target
}
