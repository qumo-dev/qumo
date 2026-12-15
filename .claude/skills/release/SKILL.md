---
name: release
description: Cut a qumo release - turn [Unreleased] in CHANGELOG.md into the next version's section, with its announcement-ready summary and Highlights, and open the release PR.
---

# Cutting a qumo release

A release is one PR that changes `CHANGELOG.md` only. Once it merges,
`tag-release.yml` tags the commit and `release.yml` publishes the binaries, the
image and the GitHub Release, whose notes are the section this PR writes.

1. **Start from current main** in a new branch (`chore/release-vX.Y.Z`).
2. **Pick the version: `v0.<minor>.<YYMMDD>`**, today's date as the patch
   field. Every release raises the minor by one; a second release on the same
   day also needs a new minor, so the version stays unique.
3. **Move the `[Unreleased]` entries** under `## [vX.Y.Z] - YYYY-MM-DD`, and
   leave an empty `## [Unreleased]` above it. Drop entries with no
   user-facing change (internal types, test-only work), and say so in the PR.
4. **Write the summary and Highlights** at the top of the section, in the
   order and wording rules of "Release notes" in CONTRIBUTING.md:
   - The summary: one or two sentences on what the release brings and who
     should upgrade. Say if peers must move together or in a deploy order.
   - Highlights: up to three entries a user would care about, each one line
     in plain words: what they can now do or what stopped breaking. No PR
     numbers, no package paths like `internal/relay`; name commands, flags,
     env vars and metrics exactly. Leave Highlights out when nothing is worth
     announcing.
   - Then the `> **Breaking for …**` lines, then the Added/Changed/Fixed list.
5. **Preview** with `sh scripts/release-notes.sh vX.Y.Z` and check it reads as
   a post on its own.
6. **Open the PR** titled `chore(release): cut vX.Y.Z`. In its body: what
   merging does (tags and publishes), why this version, the preview of the
   notes, and anything breaking or a deploy order. Do not merge it.
