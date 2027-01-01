---
type: Guide
title: Worktree lifecycle and maintenance
description: Create, inspect, repair, prune, and remove worktrees with kwt.
generated: { by: claude-code/claude-opus-5-6, at: "2026-12-27T17:33:26Z" }
---

# Worktree lifecycle and maintenance

Use kwt's core commands to create, inspect, repair, prune, and remove
worktrees. Inspection commands are read-only. Commands that remove data either
confirm the exact target or support `--dry-run` previews first.

## Create or import a worktree

Create a new branch and worktree together:

```sh
kwt add -b feature/new-ui
```

Check out a branch that already exists locally or on a remote:

```sh
kwt add --from origin/feature/review feature/review
```

Existing-branch worktrees start inert: kwt skips repository setup, file copies,
and workspace launch until you inspect the checkout and open it explicitly:

```sh
worktree=$(kwt get feature/review) && kwt changes "$worktree"
kwt open "$worktree"
```

`kwt pr import` creates the same inert checkout for a GitHub pull request, with
exact push routing and an isolated tmux socket. See
[Pull-request automation](../reference/pull-requests.md) before automating that
workflow.

## Inspect current state

Use `kwt status` for a summary of the current repository's worktrees: branch,
uncommitted changes, commits ahead or behind upstream, and recent activity. Add
`--global` to cover the worktrees of every repository under `worktree.basedir`:

```sh
kwt status
kwt status --global
```

`--global` leaves out checkouts elsewhere, such as a project's main checkout in
another directory. Run `kwt status` inside that project to see them.

Use `kwt changes` to list the exact changed files in one registered worktree:

```sh
kwt changes /path/to/worktree
kwt changes /path/to/worktree --json
```

The output separates staged changes from working-tree edits and includes
untracked files, renames, copies, deletions, and conflicts. kwt checks the
worktree's `generation` before and after reading status so a replaced checkout
never produces a stale snapshot.

Both commands are read-only. Use `kwt list --json` when scripts need current
inventory alongside session endpoints. If a linked worktree's `.git` file
stalls on a permission prompt (such as macOS TCC) or fails with a permission or
I/O error, healthy siblings still list and operate while that entry is marked
`unreadable`.

## Diagnose structural problems

Run `kwt doctor` when a repository moved, a directory was deleted outside kwt,
or Git and kwt disagree about a worktree:

```sh
kwt doctor
```

Doctor checks broken Git backlinks, stale metadata, and registry drift without
changing anything. Review the **Ready to fix** and **Needs review** groups
before applying repairs:

```sh
kwt doctor --fix
```

`--fix` applies only repairs with one safe answer, then rescans and prints
anything that still needs your decision. Each finding under **Needs review**
names the next step:

- After you move a repository that has linked worktrees, run `kwt doctor` in its
  new location. Run the `kwt projects recover` command it prints, then
  `kwt doctor --fix`.
- After you rename a worktree folder, run the `git worktree repair` command that
  doctor prints. Keep the folder; it is your only checkout.
- When a worktree's drive is disconnected, doctor leaves the worktree alone.
  Reconnect the drive.

Use `--json` for a versioned report or
`--quiet` when a script only checks the exit status. Doctor requires Git 2.31
or newer.

## Set an expiration

Give a trial worktree an expiration when you create it, then change it if the
trial turns into real work:

```sh
kwt add -b trial --expires 7d
kwt expire trial 30d
kwt expire trial never
```

`kwt expire` takes an exact branch or an absolute path. `kwt list --json` shows
the date as `expires_at`. An expired worktree stays until you run
`kwt prune --expired`.

## Remove merged or expired worktrees

`kwt prune` requires an explicit policy and Git 2.31 or newer. Preview every
decision first:

```sh
kwt prune --expired --dry-run
kwt prune --merged --dry-run
```

Then run without `--dry-run` to remove eligible worktrees:

```sh
kwt prune --expired
kwt prune --merged
```

Expiration pruning targets live worktrees whose configured expiration time has
passed. `--force` allows removing a dirty expired worktree while still
enforcing kwt's generation checks. A detached worktree whose commit is in no
branch, tag, or stash is kept, even with `--force`; create a branch for the
commit first.

Merged pruning requires a confirmed merged GitHub pull request whose head SHA
matches the worktree's `HEAD`, and it preserves the local branch. In an
interactive terminal, kwt prompts (defaulting to no) before removing a merged
worktree that still contains local files. JSON and unattended runs report
`confirmation_required` and skip removal. Merged pruning has no `--force`
flag.

Both policies skip a worktree that a running process, such as an agent, uses as
its working directory. `--force` and confirming the prompt do not change that.

Bare `kwt prune` exits with a usage error; use `kwt doctor --fix` for
structural metadata cleanup.

## Remove one worktree directly

Preview the target before deleting anything:

```sh
kwt remove --dry-run feature/old
```

Remove the worktree alone, or remove its local branch too:

```sh
kwt remove feature/old
kwt remove -b feature/old
```

Part of a branch name or path opens the picker. Without a terminal, kwt lists
the candidates and deletes nothing.

Direct removal refuses dirty worktrees and checkouts used as the working
directory of a live process, listing the blocking PIDs. `--force` overrides
those two checks; inspect the files and stop running processes before using it.
Untracked files count as dirty even when Git's `status.showUntrackedFiles` is
`no`. Run `git status -u` in the worktree to list them.
Edits also count when you hid the file from Git with `git update-index
--skip-worktree` or `--assume-unchanged`. `kwt status` does not show them, so the
error names the files. `kwt prune` reports the same case as `hidden_changes`.
Deleting an unmerged branch is separate and requires `--force-delete-branch`
alongside `-b`.

`--force` also stops the worktree's own kwt session. A worktree with initialized
submodules can only be removed with `--force`. Git does not report its local
changes first, so check them yourself.

Direct removal and `kwt prune` also keep a worktree with a rebase, merge,
cherry-pick, revert, or bisect in progress, even if its files are clean. Finish or
abort the operation, or use `kwt remove --force`. `kwt prune` reports
`operation_in_progress`.

A Git-locked worktree stays intact even with `--force`. The error prints Git's
lock reason when recorded and gives you the quoted `git worktree unlock`
command. Check why the worktree was locked before unlocking it from its
repository and retrying.

A worktree that contains another registered worktree also stays intact, even
with `--force`. Coding agents often create these in an ignored folder such as
`.claude/worktrees`, so the outer worktree can look clean while the inner one
holds uncommitted work. The error names each inner worktree. Remove those first,
or move them with `git worktree move`, then retry. If the error says that another
repository may own a folder, do not delete it. Run `kwt doctor` and follow its
advice. `kwt prune` reports the same case as `nested_worktree`.

This also protects a worktree of a different repository, if kwt knows it: its
repository is a registered project, or kwt created the worktree. kwt cannot see
worktrees of other repositories, or full clones, in an ignored folder. Check such
folders yourself before you remove the outer worktree.

Automation can bind removal to the `generation` and tmux endpoint from
`kwt list --json`. See [`kwt remove`](../reference/cli.md#kwt-remove) for those
flags.

## Understand safety stops

When kwt declines or cannot finish a mutation, it reports a specific outcome:

- `doctor_required` means the path or metadata needs structural inspection,
  commonly because a prune candidate's directory is already gone. Run
  `kwt doctor`, review the report, and use `kwt doctor --fix` for safe repairs.
- `cleanup_incomplete` means Git deregistered the worktree, but files remain at
  the reported path. kwt completes guarded registry, session, and fleet
  bookkeeping; inspect and remove only the remaining files you recognize.
- A dirty-worktree stop preserves local edits. Commit, move, or discard them
  before retrying unless you intend to use the force or confirmation path.
- A live-process stop protects a shell, agent, or tool whose working directory
  is inside the checkout. Stop the listed PIDs before retrying. Confirming
  "discard changes" in the dashboard does not skip this check. If only the
  worktree's own tmux session is in the way, the dashboard closes it and then
  deletes the worktree. It runs every other check first, so a refusal for
  another reason, such as uncommitted files, a Git lock, or a process outside the
  session, leaves the session open. The dashboard does not close the session of
  an imported pull request, a Core workspace, a session that shares its windows
  with another one, or the session it runs in. If an agent starts working after
  you were asked, its session stays open too.
- An `unreadable` worktree means its `.git` file or its repository timed out or
  failed with a permission or I/O error. Read-only commands keep working for healthy siblings,
  and mutating commands (`remove`, `prune`, `doctor --fix`) refuse the
  unreadable worktree by name. If the reason is that the repository did not
  respond, reconnect its drive or share. The dashboard and `kwt list -g` try it
  again after one minute.
- A worktree missing from `kwt list` can mean another clone's checkout now uses
  its path. Run `kwt doctor` to confirm it, then `kwt doctor --fix` to remove the
  stale record. The files at the path are kept. If doctor asks for review
  instead, follow its advice first, such as moving a checkout out of the worktree
  that contains it.
- A contended `kwt-worktree.lock` timeout or cancellation names the holding
  process's PID and command so you can find what is holding the repository lock.
- `inventory_timeout` means a stalled daemon inventory refresh hit its time
  limit; the next request starts fresh without restarting the daemon.
- A stale-generation, registration, or session error means the workspace
  changed after you listed it. Refresh inventory and decide again with the new
  values.

For exact JSON fields, error codes, and exit statuses, see the
[CLI reference](../reference/cli.md).

## Per-worktree scratch directory (`KWT_SCRATCH_DIR`)

kwt assigns each worktree an owner-private scratch folder outside the checkout
at `$KWT_HOME/scratch/<generation>` and exports its path as `KWT_SCRATCH_DIR`
to setup commands, launched tmux or Herdr Core workspaces, and `kwt exec`
(including `kwt exec --on`). Agents and scripts can place private caches or
temporary artifacts there without leaving orphaned directories behind:
`kwt remove --dry-run` and `kwt prune --dry-run` preview its size, and removal
deletes it automatically with the worktree.

## Shared Go build cache and `-trimpath`

Without `-trimpath`, Go embeds absolute source paths in compiled packages, so
every worktree compiles and stores its own separate copy of packages in
`GOCACHE`. When a Go project (`go.mod`) has more than one worktree and
`-trimpath` is not set in `GOFLAGS`, `kwt doctor` reports an advisory with the
cache size and recommends:

```sh
go env -w GOFLAGS=-trimpath
```

**Debugger trade-off:** `-trimpath` strips local filesystem prefixes from DWARF
debug info, so interactive debuggers such as Delve need a path substitution
mapping (or a one-off `GOFLAGS=-trimpath=false` build) when stepping through
source files.

To cap total Go build cache growth from rapid edits across many worktrees, set
`cleanup.go_cache_max_size` (for example `"50GB"`) in global `config.toml` and
preview with `kwt clean --go-cache --dry-run`. Once the limit is exceeded (or
when `--go-cache` is passed), `kwt clean` wipes the entire shared Go build
cache with `go clean -cache`—it does not selectively trim older entries.
Clearing the cache makes the next build in every worktree slower and is skipped
whenever a Go build is running.
