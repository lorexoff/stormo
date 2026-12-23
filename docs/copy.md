# What a job gets of your code

A job runs on a copy of the project: the tracked files as they are on the disk, uncommitted changes included, and the
new files that git does not ignore. `snapshot.exclude` in `stormo.yaml` leaves files out.

## Files that git does not look at

A file marked with `git update-index --assume-unchanged` or `git update-index --skip-worktree` is copied as it is on
the disk. Git does not tell its changes, so such a run counts as one with local changes, never as one of the commit.
Files left out by a sparse checkout are not on the disk: they are not in the copy, and `stormo run` and
`stormo validate` say how many.

## Names that a disk takes for the same

Some disks, such as that of a Mac, take `Readme.md` and `readme.md` for the same name, two ways to write an accent, or
`straße` and `strasse`. Only one of the two files can be there, so the copy is refused, here or on the node, with both
names. Rename one, or keep the job on machines that tell them apart, for example with `needs: { os: [linux] }`.

## Files changed through a memory mapping

Stormo reads again only the files whose size, dates or identity changed. A program that maps a file in memory and
writes to it, as some databases and editors do, may leave the dates as they were: git has the same limit. On macOS the
old content is copied for as long as the program keeps the file mapped; on Linux, sometimes, until the next change.

If a job seems to run on an old version of such a file, close the program, or delete the folder `cache/index` in the
home of Stormo (`~/.stormo` unless you set `STORMO_HOME`). Every file is then read again.

## What is left out

Two kinds of files stay on your computer without a word:

- those that git ignores;
- untracked files whose name starts or ends with `.env`, because they usually hold secrets. A tracked one is copied.
  The [secrets of a job](configuration.md#secrets) have another way to the node.

## What is refused

Instead of running on a copy that lacks something, Stormo stops with exit code 4 and names the files:

| Found | What to do |
|---|---|
| Files that look like keys: `.pem`, `.key`, `.p12`, `.pfx`, `.p8`, `.cer`, `.der`, `.jks`, `.keystore`, `.bks`, `.mobileprovision`, `.provisionprofile`, and `key.properties`, `keystore.properties`, `signing.properties` | `snapshot.allow` for a public one that git tracks, `snapshot.exclude` for the others |
| Files ending in `.access`: they hold an access string of Stormo | move them out of the project; `snapshot.allow` if they are something else and git tracks them |
| Submodules and repositories inside the project: git tells only their folder | `snapshot.exclude`, or make their files part of the project |
| Untracked files over 50 MiB | `.gitignore` or `snapshot.exclude` |
| Any file over 2 GiB | `snapshot.exclude` |
| Links that lead out of the project, names that are not UTF-8 | change them, or `snapshot.exclude` |

An excluded file is not on the node: a job that needs it fails there. Both keys are in
[configuration](configuration.md#the-project-stormoyaml).
