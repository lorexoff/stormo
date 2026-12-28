# What a job gets of your code

A job runs on a copy of the project: the tracked files as they are on the disk, uncommitted changes included, and the
new files that git does not ignore. `snapshot.exclude` in `stormo.yaml` leaves files out.

The copy is a git repository of its own, with one commit that holds the files as they were copied. `git diff`,
`git status` and `git ls-files` tell what the job changed. It has no history, branches, tags or remote:
`STORMO_COMMIT` is the commit you started from, `STORMO_DIRTY` says if you had changes.

## Git in a job

Stormo makes the repository again for each job, on a node and on your computer alike. Nothing of your own `.git` is in
it: no settings, hooks, addresses or credentials.

What works:

- `git diff --exit-code` after a generator or a formatter, `git status --porcelain`, `git ls-files`, `git stash`,
  `git checkout -- file`, `git worktree add`. `git commit` needs a name and an address, as everywhere. What a job
  commits is gone with the next one.
- Your uncommitted changes and new files are *in* the commit: `git diff` tells what the job changed, not what you did.
- What the job makes and a `.gitignore` of the project covers is not reported, and neither are the `cache_dirs`. The
  node does not know a `.gitignore` above `stormo.yaml`, `.git/info/exclude`, nor your own `core.excludesFile`.
- Files left out with `snapshot.exclude` are not in the commit, so they do not count as deleted.
- Git compares the files byte for byte: the filters and line endings of `.gitattributes` do nothing here.

What does not: history, `git blame`, `git describe`, `git merge-base`, `origin/main`, and the tools that compare with
another commit, such as `nx affected`, `turbo --affected` and `changeset status`. They fail with an error of git, such
as `Not a valid object name origin/main`. Run them where the history is.

The commit has always the same date and author, so the same files have the same hash. It is not the hash of your
commit, which the job and its own setup find in the environment:

| Variable | Value |
|---|---|
| `STORMO_COMMIT` | the commit you started from, 40 or 64 hexadecimal digits |
| `STORMO_DIRTY` | `true` if the copy has changes since that commit, else `false` |

Neither is set if the project has no commit yet. The setup of the project does not get them, because its result is kept
for other commits. If the same code is submitted again while its job runs, that job goes on with the commit of the
first time.

Two kinds of commands need a change:

- `git init && git add -A && git commit`, to have a repository in the job, now finds nothing to commit and fails.
  Remove it, or put `rm -rf .git` before it.
- `go build` in a container with another user stops with `error obtaining VCS status`, because git refuses a
  repository of somebody else: add `-buildvcs=false`. Outside a container, Go writes in the program the hash of the
  commit of the copy: use `STORMO_COMMIT` for yours.

The `setup` of the project gets `HUSKY=0`: husky would find the repository and install its hooks, which no job needs. If
another tool writes files because it finds a repository, the result has a warning that names them: add them to
`cache_dirs`, or the setup runs at every job.

An artifact pattern such as `**` leaves `.git` out, unless it names it.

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
