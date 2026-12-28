---
type: Guide
title: Quickstart
description: Create your first worktree interactively or through automation, with optional agent session recovery.
generated: { by: antigravity/gemini-4-neon-high, at: "2026-12-06T20:26:41Z" }
---

# Quickstart

## Before you start

[Install kwt](install.md) and confirm `kwt`, Git, and tmux are on your `PATH`.
No configuration is needed before your first run.

kwt requires Git 2.20 or newer (`2.31+` for `kwt doctor`, `kwt land`, and `kwt prune`;
`2.42.0+` on macOS/Linux or `2.53.0.windows.3+` on Windows to check out existing
branches and for `kwt pr import` and `kwt exec --temp`) and either tmux 2.6 or
newer (`3.0+` for `kwt open --pane` and `kwt session` conversation saving) or Herdr Core (`hc`) when using the opt-in Core backend.

Move into a Git repository you want to manage:

```sh
cd /path/to/repository
```

## Work interactively

Open the terminal dashboard:

```sh
kwt
```

Running `kwt` registers the repository automatically and opens directly on its
primary checkout and linked worktrees. Your other registered projects refresh
in the background. Press `Escape` to view all projects together.

Press `n`, type a branch name such as `feature/new-ui`, and confirm. kwt
creates the isolated checkout and selects it. Press `enter` to start its tmux
workspace and attach, and again on any row to attach later.

Essential keys:

| Key     | Action                                     |
| ------- | ------------------------------------------ |
| `n`     | Create a new branch and worktree.          |
| `b`     | Create a worktree from an existing branch. |
| `enter` | Open or attach to the selected workspace.  |
| `L`     | Choose the workspace's tmux layout.        |
| `d`     | Remove the selected worktree.              |
| `?`     | Show the full dashboard key reference.     |
| `q`     | Quit the dashboard.                        |

When you are done with a branch, select it and press `d`. kwt confirms the
exact checkout before deleting it. If its session is still running, the question
says so, and kwt closes the session when nothing else is in the way. Primary
checkouts cannot be removed from the dashboard. If you quit while deletions or
new worktrees are unfinished, kwt lists them and asks first.

Already inside tmux? Open another worktree in a new pane in your current window:

```sh
kwt open feature/new-ui --pane
kwt open feature/new-ui --pane --agent codex
```

## Automate a worktree

The CLI runs the same lifecycle without the dashboard:

```sh
kwt add -b feature/new-ui
kwt get feature/new-ui
kwt exec feature/new-ui -- make test
kwt changes --json
kwt list --json
kwt tmux kill --yes feature-new-ui
kwt remove -b feature/new-ui
```

`kwt add -b` creates a branch, checkout, and workspace. Pass `--no-launch` when
a script needs only the directory. `kwt get` prints the matching path, and
`kwt exec` runs a command inside it. `kwt list --json` and `kwt changes --json`
return structured inventory and exact changed files.

`kwt tmux kill` closes the session that `kwt add` opened; `--yes` skips its
question, which a script cannot answer. `kwt remove -b`
deletes the worktree and its local branch. It stops if the checkout is dirty,
locked by Git, or still used by a running process. Review the reported reason
before passing `--force`.

Worktrees created from an existing local or remote branch start inert: kwt
skips repository setup and tmux launch until you inspect the checkout and open
it with `kwt open`.

## Optional: track coding agents and restore after reboots

If you run Claude Code, Codex, or Antigravity CLI (`agy`) in tmux panes, wire
up kwt's hooks once:

```sh
kwt agent-hook install --dry-run
kwt agent-hook install
```

kwt records each agent's live state on its pane and saves session layouts and
conversations. After a reboot or `tmux kill-server`, run
`kwt session restore --all` (add `--continue` to resume interrupted turns).

## Use Herdr Core terminals

Install Herdr Core so `hc` is on `PATH`. You can run a command in a persistent
Core terminal without launching tmux:

```sh
kwt add -b feature/core --no-launch
kwt herdr run -w feature/core --id dev "npm run dev"
kwt herdr list
kwt herdr attach dev
```

`run` starts detached; use `--no-detach` to attach immediately. Detach with
Ctrl+\. The terminal outlives the kwt process. When its command exits, Core
retains a finished record and output; it does not start a replacement shell.
Use `kwt herdr list --all` to include finished terminals, and use the exact
address from the list when identifiers match more than one terminal.

Stop the terminal before removing its checkout:

```sh
kwt herdr kill dev
kwt remove -b feature/core
```

These standalone commands retain their command-and-exit behavior. To use Core
for `kwt open`, automatic launch, directory workspaces, and the dashboard,
set `workspace.backend = "herdr-core"` and an absolute `workspace.core_socket`
in your global config. Core supports a
blank shell or one command per workspace; multi-pane layouts require tmux.
See [Core workspaces](../workflows/agent-workspaces.md#choose-herdr-core) for
selection, reopening, protected PRs, and removal, and [the CLI
reference](../reference/cli.md#kwt-herdr) for standalone terminal flags.

## What to read next

- [Agent workspaces](../workflows/agent-workspaces.md): tmux layouts, pane
  mode, agent hooks, and reboot recovery.
- [Worktree lifecycle and maintenance](../workflows/worktree-maintenance.md):
  status, change inspection, doctor, pruning, and removal.
- [Directory workspaces](../workflows/directory-workspaces.md): tmux workspaces
  for folders that are not Git repositories.
- [Pull-request automation](../reference/pull-requests.md): inert PR imports
  and isolated attachment.
- [CLI reference](../reference/cli.md): commands, JSON contracts, `kwt rex`,
  and SSH leases.
