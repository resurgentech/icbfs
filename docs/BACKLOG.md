# Backlog

Ideas and deferred work for icbfs that nobody has scheduled. This is not
the work queue: that is the local, gitignored `ROADMAP.md`. An entry here
is built only after it is planned into the roadmap and accepted there.
What shipped is in each commit and in icbfs-pro's `docs/LOG.md`.

Each entry says the problem, the change it would make, and where it stands.
Newest at the end.

## A reader never sees a folder half-way through a rewrite of its later states (2026-12-12, from interloc's T83-1b)

**The problem.** When a write lands in a folder dated before the folder's
newest state (a late write), the drive writes the folder's later states
again with the item in, so the folder's past shows it from its own date
(the settle). While that runs, the folder's root block and `.metadata` are
replaced version after version. Someone reading the folder as it is now
could, for a moment, be handed one of the in-between versions. This was
read from the code (`readBlock`, `internal/icbfs/filesystem.go:484`;
`statDir`, `:638`); it has never been seen or measured.

**The design that was written (2026-11-16).** Every root and `.metadata`
version but the last is written carrying, as store metadata, the version
id of the present it stands in front of. A reader of the present that meets
one reads that version instead. The step's first task was to find out
whether both stores return that metadata with a read, and what a view of
the past, the directory cache and the history cache do with such a version.

- **Must:** a reader of the present during a rewrite sees the folder as it
  was before or as it is after, never between; a rewrite cut at any request
  leaves the present as it was before; one extra read only while a rewrite
  is running, none otherwise; a program of an older build reads what it
  reads today; no stored format that an existing filesystem cannot read.
- **Gate:** `just ci`; a reader looping on the present of a folder of 300
  entries during a rewrite of 200 states sees only the two; the same with
  the rewrite cut after each request in turn.

**Where it stands.** Accepted in interloc's roadmap on 2026-11-16, never
built. The same week, for the settle's own design, the owner turned down
marks on stored versions ("I don't understand why we can't solve this using
the database alone"). So the design above probably does not stand, and
whether the problem needs solving, and by what means, is open. Moved here on
2026-12-12 on the owner's word.

## A walk of a folder tree stops when its caller gives up (2026-12-12, from interloc)

**The problem.** `(*Drive).walk` (`pkg/drive/icbfsdrive/read.go:87`) works
through a stack of folders (`:110`) and never checks its context. A caller
that has been cancelled or has run out of time does not end the walk:
whether each later folder's read then fails at once on the dead context,
or the walk carries on reading, has not been traced. It was found while
measuring the heavy requests of interloc's Drives service, which walk large
trees.

**The change.** The walk checks its context before each folder and returns
its error. A test cancels the context part-way through a walk of a tree of
many folders and shows no more than one store request after the cancel.

**Where it stands.** Cleared on 2026-12-03 as one of two items that could be
worked on, with the owner thinking it was icbfs-pro code. It is in icbfs, so
it was held. Not built. Moved here on 2026-12-12 on the owner's word.

## `icbfs-cli fs check` finds what an interrupted rewrite left behind, and `--repair` erases it (2026-12-12, from interloc's T83-5; held by the owner since 2026-11-16)

**The problem.** The filesystem check walks the filesystem as it is now.
It does not see what a rewrite of a folder's later states leaves behind
when it is cut off: stored versions that no date table lists, and folder
blocks that no state of any folder points to. Both take space for good and
nothing reports them.

**As it is.** `Filesystem.Check` and `CheckRepair` (`internal/icbfs/fsck.go`,
`icbfs-cli fs check [--repair]`) walk the present: every directory's tree,
every item's objects and links, stubs and `.refs`. They count current
objects no name leads to (`Unreachable`, the first 50 listed) and erase
none; `--repair` puts right `.refs` only. A key whose newest version is a
delete marker is skipped, so blocks a rewrite superseded and never erased,
and versions a date table does not list, are not seen. The check holds the
filesystem's whole version listing and an entry per item in memory.

**The change.**
- **Must:** the report gains, with counts and bytes: versions of a dated
  item that its date table does not list, older than a margin (writes that
  never finished); directory blocks that no state of any folder points to
  (behind a delete marker or not). `--repair` erases both, older than the
  margin only. The walk and the listing run in bounded memory (tables on
  disk).
- **Gate:** `just ci`; a rewrite cut before its commit and one cut after are
  each found and, with `--repair`, erased; a filesystem with nothing cut
  reports none; peak heap flat from 10,000 to 100,000 items.

**Two rare cases added to it (2026-11-17), also held.** Both start with a
late write's record being lost at a bad moment (a mirror daemon's database
lost), and in both the present is right and nothing notices:
- Lost after a late write that split one of a folder's blocks and before
  its settle: the folder's past, from the late date on, shows one name
  twice (the root's version from after the split with a block's version
  from before it). The check: for each folder kept in several blocks, a
  past state with a name twice. The repair, to be proved first: rebuild the
  late write's record from the store (the late item's key carries its
  creation time; the versions the late write made are those dated at that
  instant in the affected blocks' date tables) and run the ordinary settle
  with it.
- Lost while late changes wait for their settle: the late file is in the
  folder's present, so a mirror's reconcile, which compares only the
  present with its source, finds nothing to do, and the folder's past lacks
  the file from its own date up to the day it was mirrored. The check: a
  file whose own date is before the first state of its folder that names it.

**Where it stands.** Held by the owner on 2026-11-16 ("hold on T83-5"), never
planned. Moved here on 2026-12-12 on the owner's word.

## A write killed between a new version's content and its record stores that version twice (2026-12-12, from interloc's IT-34)

**The problem.** A mirror daemon writes a file's new version in two parts:
first the content, then the item's record (its `.metadata`, which names the
source's version it came from). If the daemon is killed between the two, the
next start dates the stored content correctly. But the next pass finds the
record still naming the older source version and writes the whole version
again: the file then has a second version at the same date with the same
bytes. Nothing anyone reads is different; the file's version list has one
version too many.

**The change.** The drive's update write sees that the content it is asked to
write is already stored as the newest version at that date, and writes only
the record. Each version of the source is then stored once. Where in the
update write (`pkg/drive/icbfsdrive`) the check belongs has not been traced.

**Where it stands.** Found on 2026-11-29 in the Clio Mirror daemon and
recorded as a known gap (row IT-34 of interloc's `docs/STATES.md`). Not
built. icbfs-pro's `TestLF40_IT34_ALateNewDocumentKilledInsideItsSecondVersion`
(`connectors/clio/internal/mirror/lf40_test.go`) produces it and logs the
second version; it would become the test of this fix. Moved here on
2026-12-12 on the owner's word.
