---
type: Guide
title: The kwt guide
description: Ten steps cover project registration, worktrees, agent sessions, pull requests, remote hosts, and embedding kwt.
generated: { by: antigravity/gemini-4-neon-high, at: "2026-12-06T20:26:41Z" }
---

# The kwt guide

Ten practical steps from your first repository to embedding kwt in your own
tools. Every section links to the [documentation](https://kwt.sh/docs/) for
exact flags, JSON fields, and configuration keys.

## 1. Register a project

There is no init step. Run `kwt` inside any Git repository and kwt registers it
automatically. The dashboard opens on that repository's checkouts while
refreshing your other registered projects in the background. Plain folders that
are not Git repositories work too as directory workspaces with tmux sessions.
Registrations live in `~/.config/kwt/config.toml`, or `$KWT_HOME/config.toml`.
kwt writes nothing into your repository.

See [Quickstart](https://kwt.sh/docs/get-started/quickstart/),
[Install](https://kwt.sh/docs/get-started/install/), and
[Directory workspaces](https://kwt.sh/docs/workflows/directory-workspaces/).

## 2. Create a worktree

Press `n` in the dashboard, or run `kwt add -b <branch>`, to create a branch,
its checkout, and its tmux workspace in one step. Press `b`, or run
`kwt add --from <ref> <branch>`, to check out an existing local or remote
branch. Those checkouts start inert: kwt skips repository hooks, file copies,
setup commands, and tmux until you review the files with `kwt changes` and open
the worktree with `kwt open`.

See [Create or import a worktree](https://kwt.sh/docs/workflows/worktree-maintenance/#create-or-import-a-worktree)
and [Configuration](https://kwt.sh/docs/reference/configuration/).

## 3. Configure a layout

Define reusable commands under `[agents]` and combine them into pane presets
under `[[layouts.presets]]` with `panes = ["agent:codex", "agent:roborev", ""]`.
An empty string opens a plain shell pane. Select a layout with `--layout`, the
dashboard `L` key, or `layouts.default`. Set `none` for a single blank pane. A
trusted regular repository `.kwt.toml` (trusted interactively or with
`kwt config trust`) can choose a project-specific default. To run workspaces in
Herdr Core instead of tmux, set `backend = "herdr-core"` and `core_socket` in
`[workspace]`.

See [Configure a layout](https://kwt.sh/docs/workflows/agent-workspaces/#configure-a-layout).

## 4. Run commands and split panes

Press `enter` or run `kwt open` to attach on kwt's dedicated tmux server
(`tmux -L kwt`). Inside tmux, pass `--pane` (with an optional `--agent <name>`)
to open a worktree in a new pane in your current window. Scripts can skip tmux:
`kwt exec <worktree> -- <command>` runs a command inside the worktree, and
`kwt get` prints its path. External terminal clients call
`kwt open <path> --start-session --json` and attach to the returned
`session_name`, `tmux_socket_name`, and `tmux_attach_mode`.

See [Run and inspect work](https://kwt.sh/docs/workflows/agent-workspaces/#run-and-inspect-work)
and [kwt open](https://kwt.sh/docs/reference/cli/#kwt-open).

## 5. Track agents and restore sessions

Run `kwt agent-hook install` to wire up hooks for Claude Code, Codex,
Antigravity CLI (`agy`), and ten other agents whenever their config directories
exist. Hooks report `working`, `approval`, `input`, or `done` onto tmux panes,
Rex panes, and Herdr Core terminals while leaving hooks managed by other tools
intact unless you pass `--replace`. After a reboot or `tmux kill-server`, run
`kwt session restore --all` to rebuild your saved windows, pane layouts, and
agent conversations. Add `--continue` to ask Codex and Claude Code to resume
turns cut short by the shutdown (skipping turns waiting for approval or input
and Claude Code turns stopped with `Esc`). For Claude Code or Codex panes
started without hooks, run `kwt session snapshot` while tmux and those agents
are still running so kwt records them before shutdown.

See [Track agent status with hooks](https://kwt.sh/docs/workflows/agent-workspaces/#track-agent-status-with-hooks),
[kwt agent-hook](https://kwt.sh/docs/reference/cli/#kwt-agent-hook), and
[kwt session](https://kwt.sh/docs/reference/cli/#kwt-session).

## 6. Inspect changes

`kwt status` summarizes the current repository's worktrees. `kwt status --global`
covers every repository's worktrees under `worktree.basedir`, but not checkouts
elsewhere. `kwt changes` lists changed files in one worktree, separating staged
changes from working-tree edits, untracked files, renames, deletions, and
conflicts. Both commands are read-only. In JSON mode, every worktree carries a `generation` ID. Pass
`--expected-generation` so kwt fails safely if the directory was replaced after
you inspected it.

See [Inspect current state](https://kwt.sh/docs/workflows/worktree-maintenance/#inspect-current-state),
[kwt changes](https://kwt.sh/docs/reference/cli/#kwt-changes), and
[kwt list](https://kwt.sh/docs/reference/cli/#kwt-list).

## 7. Import a pull request

`kwt pr list --project <slug> --json` fetches pull requests from GitHub.
`kwt pr import <id> --project <slug> --json` creates an inert worktree and sets
up per-worktree push routing so plain `git push` targets the contributor's
branch. Attach through `kwt pr attach <path>`, which runs the PR on its own
tmux socket, strips [kwt's own credential variables](https://kwt.sh/docs/reference/pull-requests/#automation-contract),
and disables tmux client-environment updates on attach. Ordinary exported
credentials remain your responsibility (see the
[threat model](https://kwt.sh/docs/development/threat-model/#secrets-and-machine-level-policy)).
`kwt open` and the dashboard refuse imported pull-request worktrees.

See [Pull-request automation](https://kwt.sh/docs/reference/pull-requests/) and
[kwt pr](https://kwt.sh/docs/reference/cli/#kwt-pr).

## 8. Remove and prune worktrees

`kwt remove -b <branch>` deletes a worktree and its local branch. It stops if
the checkout is dirty, locked by Git (printing Git's lock reason and unlock
command), or in use by a live process (listing the blocking PIDs). `kwt prune`
requires `--expired` or `--merged` and previews every decision with `--dry-run`.
`kwt doctor` reports broken backlinks, stale metadata, and registry drift
without modifying anything; `kwt doctor --fix` applies only unambiguous repairs
and rescans.

See [Worktree lifecycle and maintenance](https://kwt.sh/docs/workflows/worktree-maintenance/),
[kwt doctor](https://kwt.sh/docs/reference/cli/#kwt-doctor), and
[kwt prune](https://kwt.sh/docs/reference/cli/#kwt-prune).

## 9. Remote hosts and multi-machine sync

Use `kwt ssh resolve` and `kwt ssh lease` to turn system OpenSSH config into
reviewed routes and pooled connection leases (including native Win32-OpenSSH
without WSL and Tailscale SSH browser approval), then run remote commands with
`kwt ssh exec` or browse folders with `kwt workspace browse`.

Turn on `[fleet]`, run `kwt sync serve` on one hub machine (it binds loopback
only), expose that listener through a private HTTPS endpoint with a bearer
token file, and point each client's `hub_url` at that HTTPS URL, then publish
with `kwt sync publish`. The dashboard marks remote-only branches, differing
commits, and where dirty files were last seen. Press `s` on a remote-only row
to check out that branch locally. Sync is advisory: kwt never copies files or
commits, clones repositories, deletes remote worktrees, or locks branches.

See [Multi-machine sync](https://kwt.sh/docs/multi-machine-sync/) and
[SSH routes and leases](https://kwt.sh/docs/reference/cli/#ssh-route-resolution).

## 10. Embed kwt

Start with the CLI and its JSON output for scripts, editors, and remote shells.
Go applications can call `go.kenn.io/kwt` for inventory, removal, inspection,
and SSH services, `go.kenn.io/kwt/worktree` for locked Git worktree lifecycle
operations, `go.kenn.io/kwt/rex` to create, reattach to, rename, close, and
kill Rex shells and sessions, or `go.kenn.io/kwt/herdrcore` to manage local
Herdr Core terminals and stream PTYs without a TTY. Terminal front ends can attach to tmux or Herdr
Core workspace endpoints, stream [`kwt herdr list --watch`](https://kwt.sh/docs/reference/cli/#kwt-herdr),
follow and manage whole [Rex](https://kwt.sh/docs/reference/cli/#kwt-rex)
sessions locally or over the network, and lease reviewed OpenSSH routes
including native Win32-OpenSSH and multi-connection pools. Ghosthub embeds
these interfaces across local and SSH hosts.

See [Embed and connect kwt](https://kwt.sh/docs/integrations/embedding/),
[Design notes](https://kwt.sh/docs/design/), and
[Go package docs](https://pkg.go.dev/go.kenn.io/kwt).

## Documentation

The [documentation](https://kwt.sh/docs/) covers every command, JSON field, exit
status, configuration key, threat boundary, and design note. Every page is also
available as Markdown with a `.md` suffix and indexed in
[llms.txt](https://kwt.sh/llms.txt).
