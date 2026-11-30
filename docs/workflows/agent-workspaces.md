# Agent workspaces

Give each coding agent its own branch, worktree, and tmux workspace so parallel
tasks never edit the same checkout. People use the dashboard; agents and
scripts use the same lifecycle through plain commands and JSON.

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
keep approval or sandbox overrides as explicit local settings.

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

Check status across every project or list exact changed files in one checkout:

```sh
kwt status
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

Ordinary workspaces run on kwt's dedicated tmux server (`tmux -L kwt`), kept
separate from your personal tmux sessions. During an upgrade, kwt reuses a
verified matching session already running on the default server. Upgrade
cooperating clients together so an older client does not start a duplicate
session there.

The JSON result returns `session_name`, `tmux_socket_name`, and
`tmux_attach_mode`. Always read all three fields together; see
[`kwt open`](../reference/cli.md#kwt-open) for the full contract.

## Track agent status with hooks

Install kwt's hooks so tmux panes record when an agent is `working`, waiting
for `approval` or `input`, or `done`. Terminal front ends such as Ghosthub use
these pane markers to show which sessions need your attention.

Preview which agent configs kwt would touch before writing anything:

```sh
kwt agent-hook install --dry-run
kwt agent-hook install
```

Without `--agent`, kwt installs hooks for every supported agent whose config
directory already exists on the machine: Claude Code, Codex, and Antigravity
CLI (`agy`). Pass `--agent <name>` to target one agent, `status --json` to
inspect installed hooks, or `uninstall --dry-run` to preview removal.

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
never answers a prompt on your behalf.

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
