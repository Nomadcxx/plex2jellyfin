# Drive placement policy: design

Date: 2026-11-22
Status: draft for review

## Why

Plex2Jellyfin picks which library root (which physical drive) receives each new
movie and each new show. The current rules cannot keep drives evenly used:

- **Movies** (`SelectMovieLibrary`, `scoreLibrary` in `internal/library/selector.go`)
  score free space as `min(free GB, 100)`. Every drive with 100 GB or more free
  ties, and the tie goes to item count, also capped. In practice one drive wins
  over and over.
- **New shows** (`selectForNewShow`) score 60% "fewest shows" against 40% "most
  free bytes". Show count is a poor stand-in for fullness: one show can be 8
  episodes and another 400.

On 2026-11-22 a refill of about 414 movies, after the STORAGE1 disk died, placed
260 of the first 294 on STORAGE6 (87% full, 710 GB left). STORAGE3 got none, even
though it had 1.8 TB free at 48%.

What the owner wants, in their words: "consistently filled drives e.g.
70/70/70/70% across drives". Drives should converge on similar fill levels over
time. Placement alone should get them there; moving existing files purely to
even things out is "traffic for little benefit". The daemon should handle drive
pressure automatically, and users should be able to pick a different rule from
the default.

## Goals

1. New content is placed so drive fill percentages converge over time. This is
   the default policy.
2. A show is never split across drives. New episodes of an existing show always
   go to that show's drive. Doing otherwise "invite[s] issues with jellyfin and
   undermine[s] the purpose of plex2jellyfin".
3. When a drive that hosts growing shows gets close to full, the daemon acts on
   its own before imports start failing.
4. Users choose the rules: a placement policy and a pressure policy, with sensible
   defaults. Both are editable in the web UI and offered during onboarding, in the
   web setup wizard and in the installer TUI.
5. Every placement and relocation explains itself. The existing `Reason` strings
   and `plexs2jellyfin trace` show the policy and the fill numbers behind each
   decision. The movie path currently drops `Reason`; persist it the same way
   for movies and TV.
6. Docs and README describe the behaviour and the settings.

## Non-goals

- Rebalancing existing content purely for evenness.
- Detecting drive health from SMART. A manual per-drive flag covers failing or
  retiring drives for now (see "Per-drive flags").
- Pooling drives (mergerfs-style). Plex2Jellyfin stays folder-per-root.
- Changing intake, watch or seeding paths.
- **Seed-aware placement (owner's decision, deferred).** Retained seeding
  imports are not steered to the drive that holds their torrent data. They go
  through the placement policy like any other import. `HardlinkCopyTransferer`
  then hardlinks when the chosen drive happens to be the torrent's drive, and
  makes a full copy otherwise. That's no worse than today: the current selector
  rarely picks the torrent disk either. Selector signatures do not need a
  source path or device. Possible future work.

## Anti-goals (failure even if it "works")

- A show ends up split across drives.
- Files move without the user being able to see what moved, where and why.
  Relocations never delete media. See "Relocation journal" for reversal.
- Relocations ping-pong between drives (thrash).
- Content is placed on an unmounted or unavailable root. The `e9f0f3ee` guard,
  `internal/mounts`, must keep applying to every policy.
- A relocation breaks seeding or silently doubles disk use. See "Hardlinks".

## Concepts

- **Drive = filesystem, not library path.** `/mnt/STORAGE6/MOVIES` and
  `/mnt/STORAGE6/TVSHOWS` are one drive. Fill and free space come from the
  filesystem (statfs), with movie and TV roots grouped by device id. A drive is
  eligible for movies if it has a movie root, and for TV if it has a TV root.
- **Fill % counts everything on the drive,** including downloads, backups and
  other folders, because that is what the user sees in `df` and what limits
  capacity.
- **Projected fill** is the drive's fill after adding the incoming file, whose
  size is known at selection time. Policies compare projected fill, so a large
  file is not sent to a nearly full small drive.
- **High-water mark** (default 92%) is the fill level above which a drive gets no
  new movies or new shows under any policy, and above which pressure handling
  starts for drives hosting growing shows.

## Placement policies

Setting: `placement.policy`. It applies to **new movies** and **new shows** only.
Existing shows always follow their show. Known movies keep their canonical-path
rule, which stays as today.

| Policy | Rule | Who wants it |
|---|---|---|
| `even_fill` (default) | lowest projected fill % among eligible drives | most users: drives converge |
| `most_free` | most free bytes among eligible drives | users who want the biggest drive used first |
| `fill_in_order` | first eligible drive in configured order that stays under the high-water mark | users who want idle drives to spin down |

**Eligible** means: available (mounted, readable, per `internal/mounts`), enough
free space for the file plus a reserve, projected fill under the high-water mark,
and not flagged `no_new_content`. If no drive is eligible, fail with the existing
`InsufficientSpaceError`, saying which constraint ruled each drive out.

Ties break deterministically in configured library order.

Expected behaviour under `even_fill`, written into the docs so users aren't
surprised: drives that are already above the average get nothing new until the
others catch up. Today that means almost everything goes to STORAGE3 (48%) and
STORAGE10 (51%) at first.

**Franchise grouping (movies).** *My call; the owner wasn't asked.* Keep today's
franchise affinity (a new film goes next to related films), but only while that
drive stays under the high-water mark and within a tolerance of the
`even_fill` choice. Otherwise the policy decides. It is a toggle,
`placement.group_franchises`, default on. The builder picks the tolerance.

## Per-drive flags

*My call.* `no_new_content`, per drive: the drive receives no new movies or new
shows. New episodes of shows already on it still land there, because shows never
split, and pressure handling may move those shows off. It covers a failing drive
(STORAGE8 currently shows 1,664 pending sectors), a retiring drive, and a drive
that is mainly a download disk (STORAGE5 is the qBittorrent disk). Drives are
identified by mount point. Exact config shape is left to the builder.

*My call.* `evacuate`, per drive and off by default: the user sets it to drain
the drive. It implies `no_new_content`, and the relocation job then moves the
drive's shows and movies off at a deliberately low rate (small per-run and
per-day caps, one item at a time), because heavy sequential reads can finish off
a failing disk. Destinations follow the placement policy. Without this flag, a
flagged or failing drive is never emptied automatically below the high-water
mark. New work: the existing code has no evacuation trigger.

## Drive pressure

Settings: `placement.pressure_policy` and `placement.high_water_percent`
(default 92).

**Trigger.** A periodic detector, best placed as a new detector in the existing
hourly `housekeeping.detect`, finds drives above the high-water mark that host at
least one active show. "Active" means it received an episode recently; the
builder picks the window, around 60 days. Drives above the mark with no growing
content are only reported, since nothing on them will grow.

**Policies:**

| Policy | Behaviour |
|---|---|
| `make_room` (default, *my call: the owner said moving the show "would depend on the size of the show"*) | free the drive down to a target below the mark by moving, in order: (1) movies, (2) ended or inactive shows, smallest first, (3) the active show itself only if it is under a size limit. Each moved item's destination is chosen by the placement policy, excluding the pressured drive. |
| `move_show` | move the growing show(s) to a drive chosen by the placement policy |
| `report_only` | no moves; show a warning in the UI and in health, and send a notification |

The owner rejected "stop and tell me" as the *default* ("the daemon exists to
automate this"). It stays available as `report_only` for users who want it.

**Guardrails (all policies):**

- **Hysteresis:** the target after relocation sits below the trigger (for example
  trigger 92%, target 87%), and a destination must stay under the high-water mark
  after the move. This prevents thrash.
- **Caps:** at most one relocation job at a time, and a per-run and per-day byte
  cap (the builder picks defaults, roughly 500 GB/day).
- **Never move** an item with an in-flight transfer or reservation.
- **Reuse the existing move machinery:** media-file move reservations and the
  consolidate executor for safety, and DB path updates with the
  `radarr_path_dirty`/`sonarr_path_dirty` sync so Radarr, Sonarr and Jellyfin
  follow the move.
- Every relocation is recorded in the relocation journal and appears in the
  Activity feed.

### Relocation journal

*My call; reviewer finding.* No reversal machinery exists today:
`transfer.RollbackMove` only handles a failed in-progress move. Build:

- A persistent journal entry per relocated item, written by both pressure and
  evacuation relocations: item, source path, destination path, bytes, time,
  trigger and policy.
- A reverse command for one journal entry, in the CLI and API, with an Activity
  UI button if cheap. It runs the reverse move through the same move machinery.
  It is refused if the original drive would end up over the high-water mark, or
  is flagged `no_new_content` or `evacuate`, unless forced.
- No bulk or automatic undo.

### Hardlinks

Retained seeding sources are published into libraries as hardlinks
(`internal/transfer/hardlink.go`). Moving a hardlinked file to another drive frees
nothing on the source drive, because the seeding copy still holds the blocks. It
also turns the library copy into a full second copy on the destination. Pressure
planning must count reclaimable space by link count (`nlink == 1`). It should
skip or deprioritise hardlinked items, and it must not break a seeding torrent's
data.

## Configuration

- Add a `[placement]` section to `Config`, registered in
  `internal/config/sections.go` so the web settings API can get and set it.
- When the section is absent, defaults apply: `even_fill`, `make_room`, 92%,
  franchise grouping on, no flagged drives.
- The default behaviour changes for existing installs, from the capped score to
  `even_fill`. That's intended. Call it out in the release notes.
- Update `config.toml.example`.

## UI / UX

- **Settings:** a Placement page, or a section on the existing Libraries page
  (`web/src/app/settings/libraries`). It holds:
  - the policy picker with a one-line plain explanation per option;
  - the high-water mark;
  - the pressure policy picker;
  - a per-drive table showing size, used %, which roots live on it, and the
    `no_new_content` toggle;
  - a "where would the next movie or show go, and why" preview using live
    numbers.
- **Dashboard:** drive fill bars, plus a warning when a drive is over the mark.
  The builder should check what the dashboard already shows (it imports a
  `HardDrive` icon).
- **Activity:** relocation events with source, destination, size and reason.
- **Onboarding:** one step in the web `SetupWizard`
  (`web/src/components/setup`) and in the installer TUI (`cmd/installer`) to pick
  the placement policy and pressure policy. Defaults are preselected and the step
  can be skipped.

## Docs

- A docs-site guide, "How Plex2Jellyfin chooses a drive"
  (`docs-site/content/docs/guides`), covering the policies, the high-water mark,
  pressure handling, hardlinks, and the "fullest drives get nothing for a while"
  expectation.
- A reference entry for `[placement]`.
- A README feature line.
- A troubleshooting entry: "why did my file go to drive X" points at `trace`.

## Testing

- Selector unit tests with a fake filesystem-stats provider, for each policy,
  eligibility rule and tie-break.
- A convergence simulation: many placements of realistic sizes onto uneven drives
  under `even_fill`. The spread of fill % must narrow, and no drive may cross the
  high-water mark.
- An invariant test that no policy path ever places an episode of an existing
  show on another drive.
- Pressure planner tests: move order, hysteresis, caps, link-count accounting,
  and in-flight exclusion.
- The unmounted-root guard (`e9f0f3ee`) is covered under every policy.

## Left to the builder

The exact config shape (including how per-drive flags are keyed), the UI layout,
default caps and tolerances, the "active show" window, the size limit for moving
an active show, and whether placement settings sit on the Libraries page or their
own page.

## Calls made without the owner (check these)

1. `make_room` as the default pressure policy, moving movies first.
2. Franchise grouping kept, but subordinate to the high-water mark and the
   even-fill tolerance.
3. A per-drive `no_new_content` flag instead of automatic health detection.
4. A high-water mark of 92% with hysteresis, around a 5-point target below it.
5. One placement policy shared by movies and TV.
6. Reversal is a per-item reverse command over a relocation journal, refused
   against the guardrails unless forced; not a general undo system.
7. A separate per-drive `evacuate` flag to drain a drive gently; `no_new_content`
   alone never empties a drive.
