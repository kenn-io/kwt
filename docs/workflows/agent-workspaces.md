---
type: Guide
title: Agent workspaces
description: Create isolated coding-agent workspaces, configure layouts, track status, and restore sessions.
generated: { by: antigravity/gemini-4-neon-high, at: "2026-12-06T20:26:41Z" }
---

# Agent workspaces

Give each coding agent its own branch, worktree, and persistent workspace so parallel
tasks never edit the same checkout. People use the dashboard; agents and
scripts use the same lifecycle through plain commands and JSON.

## Choose Herdr Core

Workspaces use tmux by default. To use Herdr Core instead, install `hc` on
`PATH` and add this machine-wide setting to your global configuration:

```toml
[workspace]
backend = "herdr-core" # "tmux" is the default
core_socket = "/absolute/path/to/core.sock"
```

The selector applies to `kwt add` automatic launch, `kwt open`, registered
directory workspaces, and the dashboard. Repository `.kwt.toml` files cannot
change either setting, even when trusted. `core_socket` must be the absolute
local socket path of the Core instance you use for workspaces. All workspace
operations use this machine-owned route, including daemon inventory and
removal; changing ambient `HC_SOCKET` or `HC_SESSION` does not redirect them.
kwt talks to that socket directly, so inventory, refresh and removal never
start Core, and workspace terminals have no Core parent. Standalone `kwt herdr`
commands retain their usual environment-selected route.
A configured socket that cannot be reached is not proof that no workspace
survives: inventory and removal fail closed and ask you to start Core explicitly.
Keep the configured route stable until its workspaces have been stopped and
cleaned. Existing-branch creation still starts inert.

Core supports a blank login shell (`--layout none`) or one layout command in a
single terminal. kwt types the command once into the new login shell; its
completion leaves that shell available. Live reopen reuses the terminal without
typing the command again. If delivery fails, the shell stays open without it:
attach to check it, since kwt never types the command a second time. After the shell has finally exited, an explicit
open can create one new terminal; refresh and cached attachment never launch.
Finished records remain available for `hc read <address>`.

Core has no pane geometry API. Multi-pane layouts fail explicitly before
launch, and before checkout creation when launch was requested by `kwt add`.
Use tmux for those layouts. Core workspaces work without the desktop app.
Attach through `kwt open`, or use `hc attach -- <address>` for an ordinary
verified endpoint; Ctrl+\ detaches. The dashboard keeps its usual keys.

`kwt open <path> --start-session --json`, worktree inventory, and directory
workspace JSON identify Core with `workspace_runtime: "herdr-core"` and an
immutable local `workspace_address`, with `workspace_created_ms` preserving
the exact creation identity for cached attachment. These fields are separate from tmux socket
fields. Respect the attachment policy: imported PR workspaces still require
`kwt pr attach <path>` and verified provenance. A protected workspace is a
blank shell started through kwt's helper with every current kwt credential
name removed before login startup, and with keep recovery off, since recovery
would replace the helper with an unsanitized shell. kwt refuses a protected
terminal that no longer meets that policy and asks you to stop it. Ordinary
workspaces keep running across kwt upgrades and credential-policy changes.

Stop a live Core workspace before removing its worktree. The dashboard kill
operation stops the terminal while retaining history. Removal refuses while a
Core workspace runs in the checkout, including on the direct and force paths,
and names the `hc kill` command for the configured socket. A directory
workspace inside the checkout counts, including after the checkout moves or
its path is replaced by a symlink, and so does a terminal whose start is still
pending. Finished records never block removal: a permitted removal deletes the
checkout's own finished records and keeps directory workspace history.
Opening a directory inside a checkout holds that checkout's removal lock while
the terminal launches, so removal either sees it or finishes first. kwt writes
no generation marker for a directory workspace. Opening a directory inside
overlapping linked checkouts is refused because it cannot safely select one
checkout to guard; register a directory inside only one linked checkout, or
move the nested checkout out, to recover. Core has no atomic
freeze-and-delete operation; this check cannot prevent a separate Core client
from launching work outside kwt's coordination.

If launch, command delivery, or stop has an uncertain result, inspect the
record and history before taking another action; errors include Core's own
message and hint. kwt does not retry those mutations. kwt adopts only
terminals carrying its workspace labels. Standalone `kwt herdr run` terminals
cannot use the workspace contexts and are never adopted as workspaces.

## Configure a layout

A layout defines the tmux panes kwt starts for a workspace. Add reusable agent
commands and a preset to `~/.config/kwt/config.toml`:

```toml
[agents]
codex = "codex"
claude = "claude"
roborev = "roborev tui"

[[layouts.presets]]
name = "review"
arrange = "even-horizontal"
panes = ["agent:codex", "agent:roborev", ""]
```

An empty string opens a plain shell pane. Agent commands can include flags;
keep approval or sandbox overrides as explicit local settings. With tmux's
default pane sizes, `main-vertical` and `main-horizontal` start with the main
pane taking half of the window.

Layouts are opt-in. Pick one with `--layout`, `--select-layout`, the dashboard
`L` key, or `layouts.default`. Without a selection, kwt starts one blank pane.
Pass `none` to request a single blank pane explicitly.

## Create an isolated worktree

Create a branch, checkout, and workspace in one command:

```sh
kwt add -b fix/flaky-status --layout review
```

Pass `--no-launch` when an agent needs only the checkout directory. Worktrees
created from an existing local or remote branch always start inert, even when a
default layout is configured:

```sh
kwt add --from origin/fix/flaky-status fix/flaky-status
```

Inspect contributor-controlled files before opening that workspace. kwt skips
configured setup commands, file copies, and tmux launch during existing-branch
creation (unless the repository explicitly sets
`setup_unreviewed_checkouts = true`).

## Run and inspect work

Run commands inside a worktree without attaching to tmux:

```sh
kwt exec fix/flaky-status -- go test ./internal/status
```

Check the status of the current repository's worktrees, or of every worktree
under `worktree.basedir`, or list exact changed files in one checkout:

```sh
kwt status
kwt status --global
kwt changes "$(kwt get fix/flaky-status)"
```

Add `--json` when a script or agent needs live inventory or exact changed
files:

```sh
kwt list --json
kwt changes "$(kwt get fix/flaky-status)" --json
```

Each change snapshot is tied to the worktree's `generation` ID. If the checkout
is removed or replaced while Git reads it, kwt discards the stale snapshot.

## Attach or split a pane

Open the workspace in tmux:

```sh
kwt open fix/flaky-status
```

Already inside tmux 3.0 or newer and want a quick split in your current window?
Pass `--pane`, with an optional `--agent` from your global `[agents]` config:

```sh
kwt open fix/flaky-status --pane
kwt open fix/flaky-status --pane --agent codex
```

To prepare a workspace session for another terminal client without attaching
kwt itself:

```sh
kwt open "$(kwt get fix/flaky-status)" --start-session --json
```

With the default backend, ordinary workspaces run on kwt's dedicated tmux server (`tmux -L kwt`), kept
separate from your personal tmux sessions. During an upgrade, kwt reuses a
verified matching session already running on the default server. Upgrade
cooperating clients together so an older client does not start a duplicate
session there.

After `git worktree move`, `kwt open` on the new path returns to the worktree's
running tmux session. The session keeps its old name, and new windows in it
start in your home directory, because tmux still has the old folder as the
session's directory. A copy of the folder gets its own session while the original
is in place.

If tmux stops after a move, `kwt session restore` skips that session. `kwt open`
restores it, but only if you had opened the worktree at its new path before tmux
stopped.

The JSON result returns `session_name`, `tmux_socket_name`, and
`tmux_attach_mode`. Always read all three fields together. Core endpoints add
`workspace_runtime`, `workspace_address`, and `workspace_created_ms`; see
[`kwt open`](../reference/cli.md#kwt-open) for the full contract.

## Track agent status with hooks

Install kwt's hooks so tmux panes, Rex panes, and Herdr Core terminals record
when an agent is `working`, waiting for `approval` or `input`, or `done`.
Terminal front ends such as Ghosthub use these markers to show which sessions
need your attention.

Preview which agent configs kwt would touch before writing anything:

```sh
kwt agent-hook install --dry-run
kwt agent-hook install
```

Without `--agent`, kwt installs hooks for every supported agent whose config
directory already exists on the machine:

| Agent              | `--agent` name |
| ------------------ | -------------- |
| Antigravity CLI    | `agy`          |
| Claude Code        | `claude`       |
| Codex              | `codex`        |
| GitHub Copilot CLI | `copilot`      |
| Cursor             | `cursor`       |
| Factory Droid      | `droid`        |
| Gemini CLI         | `gemini`       |
| Hermes Agent       | `hermes`       |
| Muse Code          | `muse`         |
| omp                | `omp`          |
| OpenCode           | `opencode`     |
| Pi                 | `pi`           |
| Qwen Code          | `qwen`         |

Hooks managed by another tool (such as Skillshare or dotfiles) are left intact
and named unless you pass `--replace`. Pass `--agent <name>` to target one
agent, `status --json` to inspect installed and foreign hooks, or
`uninstall --dry-run` to preview removal.

See [`kwt agent-hook`](../reference/cli.md#kwt-agent-hook) for the exact pane
option format and per-agent details.

## Restore sessions and conversations after a reboot

kwt saves tmux windows, pane layouts, working directories, and running Claude
Code, Codex, and Antigravity CLI (`agy`) conversations as hooks fire or when
you run `kwt session snapshot`. Recording conversations requires tmux 3.0 or
newer.

After a reboot or `tmux kill-server`, list saved sessions and restore them:

```sh
kwt session snapshot --json
kwt session restore --all
```

Pass `--continue` to ask Codex and Claude Code to pick up turns that were cut
short when the tmux server stopped:

```sh
kwt session restore --all --continue
```

Turns recorded as waiting for your approval or input are skipped so `--continue`
never answers a prompt on your behalf. Claude Code turns you stopped with `Esc`
are also skipped (unless you pressed `Esc` before Claude replied, or another
entry followed the interruption).

Two details make day-to-day recovery smooth:

- **Agents started without hooks:** during a save (`kwt session snapshot` or a
  hook-triggered save on the same server), kwt checks running processes in panes
  that are not sitting at a shell prompt (Claude Code on Linux and macOS; Codex
  on Linux). Save while tmux and those agents are still running so they can be
  restored after a reboot or server stop.
- **Automatic restore on open:** running `kwt open <worktree>` without
  `--layout` or `--select-layout` restores a matching saved session when the
  live session is missing.

Pull-request workspaces are never saved. See
[`kwt session`](../reference/cli.md#kwt-session) for the complete JSON
contract, `forget` and `dismiss`, and known limits.

## Clean up

Check for uncommitted edits, then remove the worktree and its branch:

```sh
kwt changes "$(kwt get fix/flaky-status)"
kwt remove -b fix/flaky-status
```

Removal stops when a checkout is dirty, locked by Git, or still used as a live
process's working directory (listing the blocking PIDs). Review those conflicts
before passing `--force`. See
[Worktree lifecycle and maintenance](worktree-maintenance.md) for `kwt doctor`,
`kwt prune`, and partial-cleanup outcomes.

The dashboard refreshes the active project first and queues confirmed removals
in order so navigation stays responsive. See
[TUI and project registry](../design/tui-projects.md) for its caching and
concurrency rules.
