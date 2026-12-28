---
type: Guide
title: Directory workspaces
description: Register and manage non-Git directory workspaces with tmux or Herdr Core sessions.
generated: { by: antigravity/gemini-4-neon-high, at: "2026-12-06T20:26:41Z" }
---

# Directory workspaces

Use a directory workspace when you want a managed workspace session (tmux or
Herdr Core) for notes, scratch space, or a non-Git project. Directory
workspaces show up alongside Git worktrees in the dashboard without any Git
behavior.

## Register a directory

```sh
kwt workspace add ~/notes
kwt workspace add ~/scratch/protos --name protos
```

Names default to the folder's base name and must be unique. Re-adding the same
directory updates its name. Paths cannot contain `#`, which tmux reserves for
format expansion.

Running `kwt` from inside a plain directory also registers and selects it
automatically (except for your home directory). If the name is already taken,
the dashboard shows a warning; add the folder with `--name` instead.

## Browse folders before registering

Front ends and scripts can inspect one level of child folders without
registering anything:

```sh
kwt workspace browse /home/alice/code
```

`workspace browse` prints JSON with the resolved `path`, an `entries` array
(`name`, `path`, and an optional `project_path` for entries that are Git
checkouts), and a `truncated` flag. It skips hidden entries and symlinks,
checks at most 10,000 entries, and lists at most 1,000 folders.

## Open a directory workspace

Open a registered directory by its exact path:

```sh
kwt open ~/notes
```

Automation clients can guard the open with `--expected-session <name>` from
`kwt workspace list --json`. kwt rejects removed registrations or changed
session names before creating or repairing a session.

In the dashboard, select the directory row and press `enter`. Git-specific
columns show `-`. Press `K` to stop its live session.

A folder inside an imported pull request does not open as a directory workspace,
because its files come from a contributor. Use `kwt pr attach` for the import
instead.

## Choose a layout

Directory workspaces use the same layouts as worktrees. They start with one
blank pane unless you pick a layout or configure a default. A trusted
`.kwt.toml` inside the directory can set its own default (trust it with
`kwt config trust ~/notes` or when opening interactively):

```toml
[layouts]
default = "stack"
```

See [Agent workspaces](agent-workspaces.md#configure-a-layout) for global agent
and layout setup.

## Use structured inventory

List directory workspaces as a table or JSON:

```sh
kwt workspace list
kwt workspace list --json
```

JSON returns each workspace's `name`, canonical absolute `path`, effective
`session_name`, `session_live`, `tmux_socket_name`, and `tmux_attach_mode`
(plus `workspace_runtime`, `workspace_address`, and `workspace_created_ms` for
Herdr Core). An entry whose session kwt cannot use has `session_error` with the
reason. Entries with a `.kwt.toml` also include `config_trust`
(`trusted`, `untrusted`, or `unsafe`); entries without the file omit it. An
empty registry returns `[]`.

You do not need a running tmux server first. When no server is running,
`workspace list` reports `session_live: false`, and `open --start-session`
starts the server and creates the session automatically. It fails when the
workspace's folder is missing and no session for it is running.

To start the workspace detached for another terminal client:

```sh
kwt open ~/notes --start-session --json
```

New sessions run on kwt's dedicated tmux server (`tmux -L kwt`). A verified
matching session on the default server is reused during an upgrade. Read all
three endpoint fields together; see
[Embed and connect kwt](../integrations/embedding.md) for the client contract.

## Remove the registration

```sh
kwt workspace remove protos
```

Scripts can guard removal so a renamed or re-pointed entry stays untouched:

```sh
kwt workspace remove --if-path /home/alice/scratch/protos -- protos
```

Removal only unregisters the workspace. It never deletes files on disk or kills
a running tmux session, and kwt prints how to stop the session if it is live.
In the dashboard, `d` performs the same unregister action after confirmation.

Directory workspaces are machine-local settings: repository `.kwt.toml` files
cannot add them, and [multi-machine sync](../multi-machine-sync.md) never
publishes them. See the
[configuration reference](../reference/configuration.md#directory-workspaces)
for the `[[workspaces]]` schema.

When using Herdr Core, a directory workspace inside a linked checkout can
continue to protect that checkout from removal after `git worktree move`. This
protection is based on the checkout generation recorded at launch, which
requires the linked checkout's Git metadata to be readable and kwt to have
given the checkout a generation, as it does for every worktree it lists.
Core workspace records without that evidence use only their original paths;
stop those workspaces before moving the checkout. Removing a checkout keeps a
finished directory workspace's Core record for its path as history; only records
verified as that checkout's own are cleaned up.
