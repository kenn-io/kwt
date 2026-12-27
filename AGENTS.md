# kwt — agent guidance

## Agent rules

- Always Commit: Do not leave accepted repository changes uncommitted at the end of a task. Commit the completed work, or explicitly say why no commit was made.
- Never Squash or Amend: Do not squash commits, amend commits, or otherwise rewrite git history unless the user explicitly asks for that history rewrite.
- Do not commit rejected experiments. Revert them or ask before preserving them.
- Tests Must Earn Their Place: Verify every change, but commit a test only when a realistic later change could break the behavior unnoticed and the break would hurt: lost user data, acting on the wrong worktree, branch, or session, a deadlock or race, a security boundary, or logic with several interacting cases. Most small fixes need no new test; a manual run or a throwaway test is enough.
- Keep Tests Cheap: Extend an existing test or table before adding a function, test each behavior once at the cheapest level that catches the break, and avoid real daemons, tmux servers, and waiting unless the bug lives there. Do not test message wording, a refused flag, simple wiring, or anything the compiler or another test already covers.
- No Unrequested GitHub Comments: Do not comment on GitHub issues or pull requests unless the user explicitly instructs you to post a comment.
- User or Developer Benefit: Pull requests must have a user-facing benefit or improve the developer experience, and the body must say which one.
- No CI Polling: Do not poll GitHub or the `gh` API to watch jobs or workflow status unless the user explicitly instructs you to do so.
- No Navel-Gazing Validation Sections: Do not add a `Validation` section to a PR description for routine tests, builds, lint, formatting, or CI. Include one only when the validation was unusual, potentially surprising, manual, or otherwise important for reviewers to understand.
- No Bash Content-Assertion Tests: Do not add shell tests that only grep scripts, workflows, or config files for implementation text. Prefer exercising behavior directly or documenting a manual check.
- Documentation should move with behavior changes when practical: CLI flags, config keys, workflows, and user-facing contracts should be updated with the code.
- Keep changes focused. Do not refactor unrelated code or rewrite user changes while completing a task.
- Prefer the repo's commands for verification: `make test`, `make build`, and focused `make test TEST_PACKAGES=./path` runs while iterating. Plain `go test` skips the test harness, so tests that start tmux servers put their sockets in the developer's `/tmp/tmux-<uid>`.
- Never locate files from a path returned by `runtime.Caller` or a stack trace; builds use `-trimpath`, so those paths are module-relative. Tests run from their package directory, so use paths relative to it.
- Git prints forward-slash paths on Windows. Use `filepath.FromSlash` when tests compare Git path output with paths built by `filepath`; preserve assertions for empty paths.

## Commit messages

Commit subjects must use the Conventional Commits format. Pull requests are squash-merged: the PR title becomes the commit subject and the PR description becomes the commit body, so PR titles use the same format.

```text
type(scope): summary
```

The scope is optional and names the part of the project the change touches. Use one of these types:

- `feat`: a new capability users can see or use.
- `fix`: a bug fix users can notice.
- `perf`: faster or lighter behavior users can notice.
- `refactor`, `test`, `docs`, `build`, `ci`, or `chore`: a change that leaves product behavior as it was.

Mark a breaking change with `!` before the colon, as in `feat(api)!: remove the v1 endpoints`, and describe the break in a `BREAKING CHANGE:` footer at the end of the commit body or PR description.

This format is required. Releases and release notes are generated from these messages: the type decides whether a change appears in the notes and under which heading, and the version bump follows the largest change since the last release, from a breaking change to `feat` to `fix`.

## Context

Functions that run Git, tmux, SSH, HTTP, or another process take the caller's
`context.Context` as their first parameter. Commands pass
`cli.Context(cmd)`. A `git.Git` from `git.New` carries no context, so a
function that has one uses `git.NewWithContext(ctx, path)`.

Detach only work that must finish after cancellation: daemon drain and
shutdown, cleanup after a failed start, and test cleanup. Use
`context.WithoutCancel(ctx)` with its own deadline and a comment saying why.
`context.Background()` belongs to `main`, the askpass helper process, and
nil-context fallbacks.

Tests use `t.Context()`. `t.Cleanup` runs after that context is canceled, so
cleanup uses `context.WithoutCancel(t.Context())`.

`make lint` enforces `noctx`, `usetesting`, `fatcontext`, and govet's
`lostcancel`. `.golangci.yml` is generated: edit `.golangci.overlay.yml` and run
`make lint-config`.

## Command packages

`internal/cmd` holds the root command and the tests of the whole program. Put a
command in the package of its domain under `internal/cmd/`, and return it from
that package's `Commands`. Domain packages do not import each other; code that
two of them need goes in `cli`, `safeguard`, `daemonctl`, `hub`, or the package
that owns the concept.

Tests that build `./cmd/kwt` or call `Execute` stay in `internal/cmd`. The test
cache does not see what a nested `go build` reads, so elsewhere they can pass
from the cache after the program changed.

## Worktree lifecycle

CLI, TUI, and fleet creation use `internal/worktree.Manager.Create`, which
returns the public `worktree.CreateResult`. Keep naming, provenance records,
and warning-only setup in the application. Use the captured identity for
registry writes and retain the result for rollback; do not reconstruct cleanup
authority from a path or branch name.

The default-branch fetch runs before creation synchronization because native
Git hooks may re-enter inventory. Plain checkout uses the shared creation
reservation, releasing the mutation lock while hooks run. Existing and remote
branches use Kit's isolated checkout through a held shared scope.

PR imports hold project claim, registry path lease, then repository mutation
lock, in that order. The provenance lock is machine-wide: take it only to
reserve the import before fetching and to record it afterwards, never while
fetching or waiting for the repository lock. The reservation carries the
workspace's path and generation, so readers treat the checkout as protected as
soon as it exists. A failed import withdraws it and restores the record it
replaced only when no checkout is left on disk; otherwise it stays and protects
the leftover. A reservation has no source repository or branch until the import
is recorded, so every kwt version refuses to reuse it; attach refuses it too.
Listing uses a short scope before import. Creation, identity
finalization, and immediate rollback share the import scope; a failed
provenance save reacquires the repository lock for conservative cleanup and
must respect an active plain-creation reservation.

Setup commands of `kwt add` and the dashboard run without the project claim. The
registry path lease, taken before the claim is released, protects the checkout
instead. Release the lease before claiming the project again, and never wait for
a lease while holding the claim: `runOnWorktree` lets go of the claim first.
`kwt pr import` keeps the claim during setup.

Inventory, generation guards, removal, and maintenance use the public
`worktree` package. `internal/git.WorktreeRepository` supplies application
execution policy and the shared coordinator; it owns no lifecycle mechanics.
Keep app JSON models as projections of inventory and pass a held `Scope` to
callbacks that need more Git facts. `PrimaryPath` is an advisory path lookup
that neither acquires the mutation lock nor initializes generation files. A
bare repository's primary path is its bare root, or `main` beside `.bare`; it is
never empty. A Git directory named `.git` reports its parent even when bare,
matching `git worktree list` and kwt's project registration; this is intended
(`internal/git/git_test.go::TestBareRepositoryInventory`). Default-base selection
and branch listing stay within the Git 2.20 baseline, so do not route them through
`Inspect` or `worktree list --expire`.

Removal claims receive cleanup effects before committing registry changes.
A removed registration permits registry cleanup even if checkout files remain;
return the cleanup error afterward. Direct removal without a session guard
leaves native dirty/submodule refusal to Git after the process check, unless
the request sets `ProcessCheckLast`: the dashboard closes a session only after a
refusal proves that nothing else is in the way. Session
removal preflights before stopping a runtime and revalidates before cleanup.

Warm claims retain Kit acquisition evidence for the consumed checkout and any
new branch. Keep that result for rollback; a preexisting branch remains outside
cleanup authority, and an unknown move outcome must preserve its artifacts.
An interrupted branch checkout that remains at the original spare must discard
that spare and its unchanged new branch, so the next preparation can refill it.
Warm preparation keeps the spare's native Git lock while reset runs without
the repository lock, and unlocks only to publish it as ready. A missing spare's
registration may be discarded only while it still carries spare evidence.
Claims check out under the held lock, so they decline unless the caller's
runner disables native hooks; hook-enabled callers create through the
reservation protocol instead.

## CI runners

All CI jobs use standard GitHub-hosted runners. Pull requests run the workflow
from their own revision so workflow changes are exercised before merge.

Windows runners' temporary directories can use an 8.3 short name, and
Git rejects worktree paths longer than 260 characters. Resolve temporary
directories with `filepath.EvalSymlinks` before comparing them with paths Git
reports, and build nested worktree fixtures under a short root such as
`newShortTUITestRoot`.

<!-- BEGIN KATA (managed by `kata init --with-agents`) -->

## kata issue tracker

This project uses [kata](https://github.com/kenn-io/kata) as its shared issue
ledger. Run `kata quickstart` at the start of each session for the full agent
contract. The short version:

- Search before creating: `kata search "<keywords>" --agent`.
- Prefer updating existing issues over duplicates (`kata comment`, `kata label add`, `kata edit`).
- Default to `--agent` for ordinary reads and mutations; use `--json` only when a script needs structured data.
- Close only verified work: `kata close <ref> --done --message "<scope + verification>" --commit <sha>`.
- If work is incomplete, label `needs-review` and comment what remains rather than closing.
- Never `kata delete` or `kata purge` without explicit user authorization.

<!-- END KATA -->

Repository inventory may be opened through a normal checkout's common `.git`
directory. Resolve its primary checkout before querying worktree-only facts.
For a recorded path replaced by another repository, use the held scope's
`InspectRegistration` and `PruneRegistration`: stale cleanup removes only that
administrative entry, preserving replacement files and unrelated registrations.
Symlink paths never authorize registration cleanup.

`List` omits a linked registration whose path another repository verifiably
owns, so no command can reach that checkout through this repository. `Inspect`
reports it in `Entry.StaleGitDir`, and doctor prunes it unless
`Entry.StaleInside` names a containing worktree: removal refuses to delete a
nested checkout only while its registration exists. Doctor also keeps a record
that may hold the only copy of staged changes or a detached commit, and every
record in a reftable repository, where `HEAD.lock` does not stop Git. A `.git`
file or symbolic link that names another repository does not prove ownership: the
other repository must name the checkout in return. A mismatch without that proof,
or one at the primary checkout, still fails the listing. Remove a replaced record
with `PruneReplaced`, which probes other checkouts before it takes the lock.

Use `ObserveRegistration` for advisory repository selection before acquiring a
scope. It reads an optional marker without creating one or taking another lock;
cleanup must still revalidate through the held scope. `Quarantine` preserves
orphaned files under a caller-selected name and leaves valid checkout roots
alone. Branch cleanup after stale registration removal uses `Scope.RemoveBranch`
so checked-out branches and explicit expected revisions remain enforced by Kit.
