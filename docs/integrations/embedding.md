---
type: Guide
title: Embed and connect kwt
description: Integrate kwt through Go packages, its daemon, workspace endpoints, and SSH connections.
generated: { by: "process:kenn-hound", at: "2026-12-28T09:25:37Z" }
---

# Embed and connect kwt

kwt exposes the same worktree lifecycle used by its dashboard to scripts,
terminal front ends, and Go applications. [Ghosthub](https://ghosthub.ai)
builds on these interfaces across local and SSH-hosted machines, and any client
can use them directly.

## Choose an integration boundary

| Boundary                  | Use it when                                                                                                      |
| ------------------------- | ---------------------------------------------------------------------------------------------------------------- |
| CLI and JSON              | An agent, script, or remote shell can invoke `kwt` for each action.                                              |
| Go services               | Your Go app wants inventory, removal, change inspection, or SSH services in process (`go.kenn.io/kwt`).          |
| Go worktree package       | Your Go app wants locked Git worktree creation, recovery, warm spares, and cleanup (`go.kenn.io/kwt/worktree`).  |
| Go Rex client             | Your Go app wants to create, reattach to, rename, close, or kill Rex shells and sessions (`go.kenn.io/kwt/rex`).    |
| Go Herdr Core client      | Your Go app wants to manage local Herdr Core terminals and stream PTYs without a TTY (`go.kenn.io/kwt/herdrcore`).  |
| Local daemon              | A separate same-machine process needs shared live inventory, one lifecycle owner, or streamed operation events.  |
| Workspace and Rex bridges | Your terminal client owns rendering and needs kwt to prepare tmux or Core workspaces or bridge Rex sessions.     |

Start with the CLI unless process startup overhead or in-process composition
forces a tighter boundary. The CLI keeps kwt's command behavior, JSON schemas,
and exit statuses without requiring your client to implement daemon discovery.

Go clients can import [`go.kenn.io/kwt/rex`](https://pkg.go.dev/go.kenn.io/kwt/rex)
to create, reattach to, rename, close, and kill Rex shells and sessions. Keyed
creates (`IdempotencyKey`) require a Rex server that negotiates API revision 31
(Rex 1.0.1 or newer). Save the returned session and block IDs and pass them to
`Attach` on reconnect. Cancel the attach context or close its input channel to
detach and leave the shell running.

Go clients can import [`go.kenn.io/kwt/herdrcore`](https://pkg.go.dev/go.kenn.io/kwt/herdrcore)
to manage local Herdr Core terminals over a local socket (`Dial` or `NewClient`)
and stream terminal input, output, and resizes without a TTY (`Attach`).
Closing `AttachOptions.In` or canceling the context detaches without stopping
the terminal. When a reply to a mutating RPC is lost, the call wraps
`ErrOutcomeUncertain`; inspect live terminals before retrying.

## Use the Go packages in process

The module root (`go.kenn.io/kwt`) exports transport-neutral services and their
request and result types:

```go
import kwt "go.kenn.io/kwt"

inventory := kwt.NewInventoryService(kwt.InventoryServiceOptions{Source: source})
removals := kwt.NewRemovalService(kwt.RemovalServiceOptions{Home: kwtHome})
projects := kwt.NewProjectRemovalService(kwt.ProjectRemovalServiceOptions{
    Home: kwtHome,
})
inspections := kwt.NewInspectionService(kwt.InspectionServiceOptions{
    Inventory: inventory,
})
ssh := kwt.NewSSHService(kwt.SSHServiceOptions{
    Home:              kwtHome,
    AskpassExecutable: helperPath,
})
```

Read current project and worktree snapshots from `InventoryService`, then pass
the returned `generation` and registration fields back to `RemovalService` or
`ProjectRemovalService` so mutations apply only to the exact target reviewed.
`InspectionService` returns one generation-checked changed-file snapshot.

`RemovalService` checks the host process table by default and stops if a live
process is using the worktree or if the check is inconclusive. Embedders with
their own process-isolation check can supply `RemovalServiceOptions.ProcessGuard`
to replace kwt's default check while still honoring explicit `Force` requests.

An SSH lifecycle owner also supplies an executable that dispatches
`kwt.RunSSHAskpassHelper` before normal application startup, keeping prompt
transport inside kwt's reviewed channel.

For lower-level Git worktree lifecycle without kwt's registry or daemon, import
[`go.kenn.io/kwt/worktree`](https://pkg.go.dev/go.kenn.io/kwt/worktree). It
provides repository locks (`Coordinator`), worktree creation, inventory,
recovery, quarantine, removal, and warm spare checkouts while letting your
application choose lock locations, identity markers, and Git execution policy.

Supporting packages:

- [`go.kenn.io/kwt/rex`](https://pkg.go.dev/go.kenn.io/kwt/rex): create,
  reattach to, control, rename, close, and kill Rex shells and sessions.
- [`go.kenn.io/kwt/herdrcore`](https://pkg.go.dev/go.kenn.io/kwt/herdrcore):
  manage local Herdr Core terminals, subscribe to events, and stream PTYs
  without a TTY.
- [`go.kenn.io/kwt/service`](https://pkg.go.dev/go.kenn.io/kwt/service): stable
  error descriptors and operation-event contracts.
- [`go.kenn.io/kwt/pkg/models`](https://pkg.go.dev/go.kenn.io/kwt/pkg/models):
  shared wire models, including tmux and Core attachment fields.
- [`go.kenn.io/kwt`](https://pkg.go.dev/go.kenn.io/kwt): root constructor
  options and service types.

## Use the local daemon

kwt runs one writable daemon per canonical `KWT_HOME`. It binds an ephemeral
loopback port, writes an owner-only runtime record, and requires clients to
verify the process identity before sending its bearer token. Never assume a
fixed port or expose the daemon over a network.

The versioned HTTP API serves live worktree inventory, repository-config trust,
worktree and project removal, operation event streams, and reviewed SSH route
and lease management, alongside status (including `oldest_active_work_seconds`
when work is active) and graceful shutdown endpoints. Check the daemon's
advertised capabilities before using an optional feature: require
`ssh.lease.connections.v1` when leasing an extra OpenSSH master with a nonzero
connection index, and require `workspace.core.v1` for inventory or worktree and
project removal when `workspace.core_socket` is configured so the daemon checks
Herdr Core terminals. Stalled inventory refreshes fail with
`inventory_timeout` so subsequent requests start fresh, and contended
`kwt-worktree.lock` timeouts include `lock_holder_pid` and redacted
`lock_holder_command` details.

See [Local service daemon](../design/daemon.md) for discovery, authentication,
replacement, capabilities, routes, and errors. On a remote host, invoke that
host's `kwt` CLI over SSH; the remote CLI talks to its own loopback daemon.

The daemon does not serve tmux routes. Session setup remains a CLI or
in-process operation.

## Attach to tmux and Rex endpoints

Worktree and directory-workspace JSON describes each tmux endpoint with three
fields:

| Field              | Meaning                                                                                |
| ------------------ | -------------------------------------------------------------------------------------- |
| `session_name`     | Exact tmux session to attach to.                                                       |
| `tmux_socket_name` | Named server or protected socket; an empty value depends on `tmux_attach_mode`.        |
| `tmux_attach_mode` | `direct` for an ordinary endpoint or `protected` for the pull-request attachment flow. |

Never infer attachment policy from whether `tmux_socket_name` is empty. With
`direct`, an empty socket names a verified adopted session on tmux's default
server. With `protected`, an empty socket is unresolved and must not be
attached.

Immediately before a direct attachment, prepare the session and use the
returned endpoint:

```sh
kwt open /exact/workspace/path --start-session --json
```

For `tmux_attach_mode: "protected"`, call `kwt pr attach /exact/workspace/path`
with guarded inventory flags when attaching from a user selection. See
[Attaching from other tools](../reference/cli.md#attaching-from-other-tools)
for direct, adopted, nested, and protected behavior.

When the host sets `workspace.backend = "herdr-core"`, workspace and inventory
JSON records add `workspace_runtime: "herdr-core"`, `workspace_address`, and
`workspace_created_ms`, omit `tmux_socket_name`, and report
`tmux_attach_mode: "none"` (or `"protected"` for an imported pull request).
Treat `workspace_address` and `workspace_created_ms` together as the exact
observed identity, and do not attach with tmux when `tmux_attach_mode` is
`"none"`. See [Choose Herdr Core](../workflows/agent-workspaces.md#choose-herdr-core)
and [`kwt herdr`](../reference/cli.md#kwt-herdr).

Additional hooks for embedding terminal front ends:

- **Config trust status:** `kwt projects --json` and `kwt workspace list --json`
  report `config_trust` as `trusted`, `untrusted`, or `unsafe` whenever a
  `.kwt.toml` exists. Run `kwt config trust [path]` (or pass `--yes` without a
  terminal) to record trust without calling `kwt open`.

- **Terminal features:** set `KWT_TMUX_CLIENT_FEATURES` (for example
  `hyperlinks,RGB`) to forward client features via `tmux -T` on new attachments
  (tmux 3.2+; hyperlinks need 3.4+).
- **Agent status badges:** run `kwt agent-hook install` so Claude Code, Codex,
  `agy`, and the other
  [supported agents](../workflows/agent-workspaces.md#track-agent-status-with-hooks)
  write `@kwt_agent` tmux pane markers (`working`, `approval`, `input`, `done`)
  and emit OSC 7501 child records (`id=kwt`) when running
  directly inside Rex panes or Herdr Core terminals.
- **Deliberately closed sessions:** call
  `kwt session forget --socket-name NAME ...` when closing a session on purpose
  so `kwt session restore` does not offer it later, even if the server already
  exited. `kwt tmux kill` does this for you.
- **Rex sessions and windows:** use `kwt rex ls --json` (returning `sessions`
  and `terminals` with `statuses`), `kwt rex attach [--session SESSION_ID]
  BLOCK_ID`, `kwt rex control WINDOW_ID` or `kwt rex control --session
  SESSION_ID`, `kwt rex new`, `kwt rex rename`, `kwt rex close`, and
  `kwt rex kill` to inspect, attach to, control, and manage
  [Rex](https://www.superlogical.com/rex/docs) sessions locally or over the
  network via `REX_SERVER`. Missing targets on `rename`, `close`, and `kill`
  exit with status `3`; `kwt rex kill` exits with status `4` when the
  connection drops after sending `session.destroy`. See
  [`kwt rex`](../reference/cli.md#kwt-rex).

## Resolve and hold SSH connections

The SSH service resolves system OpenSSH configuration into a credential-free
route snapshot and acquires generation-bound connection leases. It preserves
direct and `ProxyJump` order and refuses routes it cannot review safely.

Route snapshots use `SSHProjectionPolicyV2`. The deprecated
`SSHProjectionPolicyV1` constant remains only for Go source compatibility.

Select host-key policy explicitly:

- `review` lets a prompt-capable client show the host, algorithm, and
  fingerprint before answering OpenSSH.
- `strict` is for unattended commands and accepts only keys OpenSSH already
  trusts.

Leases stream ordered progress and authentication prompts (including Tailscale
SSH browser approval links) and stay bound to the reviewed route generation.
Per-destination options include `--compression=yes|no`,
`--forward-agent=yes|no`, and `--connection <n>` (1 through 15) to lease extra
OpenSSH masters when you need more concurrent sessions than the server's
`MaxSessions` limit. On platforms whose OpenSSH lacks `ControlMaster`
multiplexing (including native Win32-OpenSSH without WSL), `kwt ssh lease`
verifies connectivity and host-key review with a connect-time probe and issues
a masterless lease for non-interactive authentication.

Release leases when finished and close an in-process `SSHService` on shutdown.
The daemon expires abandoned leases automatically and bounds connection
cleanup.

Use `kwt ssh resolve` and `kwt ssh lease --json` from a subprocess, or
`kwt ssh exec` and `kwt ssh copy` for single commands and file transfers. Let
kwt build the OpenSSH and SFTP invocations directly; do not reconstruct private
arguments from a route snapshot.

## Handle operations and errors

Across Go, HTTP, and JSON CLI responses, inspect the structured error object:

- `code`: stable failure category for branching logic.
- `retryable`: whether the category allows another attempt after its documented
  remediation.
- `details`: typed evidence for that error code.
- `message`: human explanation that may change between releases.

Operation streams carry one opaque operation ID and monotonically increasing
sequence numbers. Reconnecting clients ask for events after their last accepted
sequence, bind every prompt response to its exact `prompt_id`, and read until
the terminal event arrives.

If kwt returns `operation_outcome_unknown`, stop and refresh inventory to check
the live state. Do not blindly replay the mutation, because the original
operation may have succeeded.
