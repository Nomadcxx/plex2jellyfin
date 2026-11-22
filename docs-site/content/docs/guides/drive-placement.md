---
title: How Plex2Jellyfin Chooses a Drive
description: Placement policies, the high-water mark, and why a file landed on a particular drive.
---

When you have more than one library root, the daemon picks which one receives
each new movie and each new show. A "drive" here is a filesystem:
`/mnt/STORAGE6/MOVIES` and `/mnt/STORAGE6/TVSHOWS` share one drive. Fill
percentages come from the filesystem itself, so they match what `df` reports
and count everything on the drive, including downloads and other folders.

The settings live in the [`[placement]`](/docs/reference/configuration#placement)
section of `config.toml` and on the **Settings → Placement** page.

## What the policy decides, and what it doesn't

The placement policy applies to **new movies** and **new shows** only.

- **New episodes of a show you already have go to that show's drive.** A show
  is never split across drives, whatever the policy and however full that
  drive is. Splitting a show confuses Jellyfin.
- **A movie you already have** (a replacement or upgrade) goes back to the
  folder it already lives in.
- With a **single library root**, everything goes there.

## Policies

**Even fill** (`even_fill`, the default). The new file goes to the drive that
will have the lowest fill percentage after the file lands. Over time, drives
converge toward the same fill level. Drives that are already above the
average get nothing new until the others catch up, so for a while almost all
new content may land on your one or two emptiest drives. That's expected.

**Most free space** (`most_free`). The new file goes to the drive with the most
free bytes. A large drive gets used before a small one, even if the large
drive is fuller by percentage.

**Fill in order** (`fill_in_order`). The new file goes to the first drive, in
the order your library roots are listed, that stays under the high-water
mark. One drive fills before the next starts, so idle drives can spin down.

When two drives tie, the one listed first in your library roots wins.

## The high-water mark

`high_water_percent` (default `92`) is a hard ceiling for new content. A drive
whose fill would go above it after the file lands receives no new movies or
new shows under any policy. Existing shows on that drive still get their new
episodes.

If every drive is over the mark, new movies and new shows are not imported.
The import fails with an "insufficient space" error that lists each drive and
why it was ruled out, for example `/mnt/STORAGE5/MOVIES: over high-water 93.1% > 92%`.
The daemon retries later. Free space on a drive, or raise the mark.

## Franchise grouping

With `group_franchises = true` (the default), a new film goes next to related
films, such as a sequel next to the original. This applies only when the
drive holding the related films is under the high-water mark and within
**10 percentage points** of the drive the policy picked. Otherwise the policy
decides.

## Keeping new content off a drive

`no_new_content` lists drives that receive no new movies or new shows. Use it
for a drive that is failing, being retired, or mainly used for downloads.
List the drive's mount point (`/mnt/STORAGE8`) or a single library root
(`/mnt/STORAGE8/MOVIES`). Shows already on a flagged drive keep getting new
episodes there, because shows never split. You can toggle the flag per drive
on the Placement settings page.

## Torrents and hardlinks

Imports from seeding roots go through the placement policy like any other
import. When the chosen drive is the one holding the torrent data, the
library copy is a hardlink and takes no extra space. When it's a different
drive, the daemon makes a full copy, and the file then takes space on both
drives until the torrent is removed.

## Why did my file go there?

```bash
plex2jellyfin trace "Some.Movie.2024"
```

`trace` shows the decision for a file, including a `placed` line with the
policy and the fill numbers behind it, for example:

```
  placed     even_fill: /mnt/STORAGE3/MOVIES 48.0% -> 48.2% (5 eligible)
```

The Placement settings page also previews where the next movie and the next
show would go, using live numbers.
