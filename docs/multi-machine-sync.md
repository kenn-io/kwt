---
type: Guide
title: Multi-machine sync
description: Compare observed worktree state across trusted machines and create local worktrees from remote observations.
generated: { by: claude-code/claude-opus-5-6, at: "2026-12-27T17:32:30Z" }
---

# Multi-machine sync

Use multi-machine sync to compare worktree state across your trusted development
machines. It shows where a branch exists, whether machines observed different
heads, and where dirty files were last seen. You can then create a local
worktree from a remote-only branch observation.

This state is advisory. kwt does not transfer files or commits, clone
repositories, delete remote worktrees, or lock a branch on another machine.

## Compare machines in the dashboard

When sync is enabled, the dashboard combines remote observations with local
worktrees:

- `WORKSPACE` shows `remote` when a row exists on another machine but not here.
- Selected-row details name the source machine and path.
- `HEADS` shows `local only`, `remote only`, or a differing source host. Local
  rows can also show Git push and pull counts such as `↑2` or `↓1`. If the hub
  cannot be read, a warning gives the reason and `unknown` replaces `local only`.
- `CHANGES` shows local counts such as `~3 ?2`, or prefixes them with `remote`
  when only another machine reported changes.
- Wide terminals can show a `MACHINES` column. Narrower views keep worktree
  status visible instead.

The command-line view publishes this machine best-effort, then reads the hub:

```sh
kwt sync status
```

## Create a local worktree from a remote observation

Select a remote-only branch row and press `s`. kwt uses the matching local
project and its normal worktree naming rules. The branch must already be
available in the local repository or on a fetched remote. If you still have an
old local copy of the branch that is only behind, kwt moves it forward to the
reported commit. It never moves a local branch that has commits of its own.

If the source machine has unpushed commits, push or fetch them first. When the
hub supplied a head commit, kwt verifies that the new worktree matches it and
removes the checkout if it does not. Dirty files are never copied.

Remote-only sync skips repository setup, including `copy_files` and
`setup_commands`. Review the checkout before pressing `enter` to start its
workspace. Detached-head observations are shown for awareness but cannot be
synced by the current protocol.

## Configure a hub and clients

Multi-machine sync is disabled by default. One machine runs the loopback hub;
every enabled machine publishes its latest local manifest to that hub.

```toml
[fleet]
enabled = true
host_id = "host-a"
hub_url = "https://host-a.example"
token_file = "~/.config/kwt/fleet.token"

[fleet.hub]
listen_addr = "127.0.0.1:8787"
store_path = "~/.local/share/kwt/fleet/state.json"
```

Provide the bearer token through `token_file` or `token_env`; do not put it
directly in `config.toml`. Anyone who has the token can read and change the
synced state, so generate it instead of choosing one, for example with
`openssl rand -hex 32`, and keep the file readable only by you. A hub URL must use HTTPS unless it names a loopback
host. The hub itself accepts only a loopback listen address, so expose it
through a private TLS endpoint that forwards to the listener.

Before a client sends the token or its worktree list, it checks that the hub has
the same token. Another program that listens on the hub's port, for example while
the hub is stopped, receives neither. Update kwt on the hub machine first. An
updated client does not sync with an older hub, and reports that the hub did not
prove that it has your token. Older clients still work with an updated hub.

Set `hub_url` to the final address of the hub. Clients do not follow redirects.

Start the hub and publish from a client with:

```sh
kwt sync serve
kwt sync publish
```

Successful local worktree mutations also publish best-effort when sync is
enabled. Reading the worktrees can take up to 5 seconds and sending the list up
to 2 seconds. A publication failure produces a warning but does not turn a
completed local mutation into a failure. If a repository under
`worktree.basedir` does not respond, kwt publishes nothing, so the hub keeps the
rows from the last publication.

## Understand freshness and differences

Each machine reports the Git facts it can see locally: branch or detached head,
head commit, ahead and behind counts against its own remote-tracking refs, dirty
counts, path, and last activity. It leaves out checkouts made by
`kwt exec --temp`, also those that kwt kept, until you create a branch in them.
It also leaves out a project when no repository starts at its registered path.

The combined view does not claim ancestry that no machine proved. If two hosts
report different heads, kwt says they differ. It says one is behind only when
the local clone has the commits needed to establish that relationship.

The hub keeps the latest manifest for each host until you remove it. Forget a
retired or renamed machine so its old observations disappear:

```sh
kwt sync forget old-host
```

The command confirms what it removed, and fails when the hub does not know the
host ID.

kwt warns when two machines publish the same `host_id`. Give each machine its
own, then forget the shared ID to clear the warning. kwt tells machines apart by
a random ID in `~/.config/kwt/machine-id` (or `$KWT_HOME/machine-id`), so a new
hostname alone does not cause the warning. Do not copy that file to another
machine, for example with synced dotfiles.

A reinstall or a deleted kwt home also gives the machine a new ID, and kwt then
warns that the machine ID changed. If no other machine uses that host ID, run
`kwt sync forget <host_id>` to clear the warning.

See [Multi-machine sync architecture](design/multi-machine-sync.md) for the
manifest identity, merge, freshness, and trust model.
