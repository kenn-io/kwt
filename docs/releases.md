---
type: Reference
title: Releases
description: Describe kwt versioning and release practices.
generated: { by: codex/gpt-6.1-terra, at: "2026-12-19T08:30:19Z" }
---

# Releases

kwt uses semantic versions in `vMAJOR.MINOR.PATCH` form. Because the project is
still pre-1.0, minor releases may refine command or configuration contracts;
upgrade notes in the changelog call out anything that requires action.

## How releases work

Install v0.11.0 with Go:

```sh
go install go.kenn.io/kwt/cmd/kwt@v0.11.0
```

Versioned [GitHub Releases](https://github.com/kenn-io/kwt/releases) include
platform archives, release notes, and checksums. Pushing a tag alone does not
publish a release. `v0.4.0` was the first release produced by the automated
artifact pipeline; `v0.3.0` was the first versioned tag and predates packaged
archives.

The `kenn-io/tap` Homebrew formula follows each release, so Homebrew users
upgrade with:

```sh
brew upgrade kwt
```

To install the newest tagged release through the Go module proxy:

```sh
go install go.kenn.io/kwt/cmd/kwt@latest
```

[PyPI](https://pypi.org/project/kwt/) also carries each release:

```sh
uv tool upgrade kwt   # or: pip install --upgrade kwt
```

See the [changelog](changelog.md) for the curated release history and
contributor acknowledgments.

## Choosing a version

- **Patch** releases contain compatible fixes and documentation updates.
- **Minor** releases add capabilities or revise a pre-1.0 contract.
- **Major** releases are reserved for a stable contract with explicit breaking
  changes.

Every release binary prints its version, commit, build time, Go version, and
target platform:

```sh
kwt version
```

Maintainers can follow the tagging checklist in
[Releasing kwt](development/releasing.md).
