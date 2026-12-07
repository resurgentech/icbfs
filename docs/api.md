# The drive library

A document API over **drives**, as a Go library. A host application
opens drives, says who is acting and as which profile, and the library
does the rest: listing, reading, writing, versions, named versions,
trash, drafts, copies between drives, diffs, mirroring a source, and a
permission check per item.

## What a version promises

A release tag (`v0.x.y`, `just release`) is a version of this module
that dependents `require`. Within `v0` the tag promises not to break
`pkg/drive`, `pkg/drive/icbfsdrive`, `pkg/icbfs`, `pkg/icbfstest`,
`pkg/history`, `pkg/storeflags` and `pkg/tokencmd`: what they export
stays, and additions are compatible. `pkg/clicmd` and `pkg/winfspcmd`
promise their `Main`. `pkg/fslog` and `pkg/sidecmd` are importable and
promise nothing, and `internal/` nothing. A change to the on-store
format is announced in the tag's message.

## Terms

| term | meaning |
|---|---|
| **drive** | a place in some backend's storage that users and the API deal with: a whole icbfs filesystem or a directory in one. The host keeps the list of drives. |
| **backend** | a kind of storage implementing the `Drive` interface. icbfs is the one built. |
| **filesystem** | an icbfs filesystem in a bucket's master block. One filesystem can back several drives (the whole tree, or subtrees). |
| **registered bucket** | a bucket the host knows: endpoint, name, credentials. Filesystems are created in registered buckets. |
| **actor** | who is acting: a user or an agent, named by the host. |
| **profile** | who the actor is on a drive's storage: a Windows SID, its groups' SIDs and its domain's, or a POSIX uid and gids. `ByMode` is for an actor with no uid on a primary-POSIX drive (a Windows user's, say): items are checked by their mode bits alone, as a Windows mount does. `System` skips the item checks, for the library's own housekeeping, never for a user. |
| **version** | one state of a file's content: shown as a time, carried with an ID. |
| **named version** | a name for a time, on a drive or a whole filesystem: a snapshot that copies nothing. |
| **side store** | an icbfs filesystem where the library keeps its own data about documents (drafts), whatever drive the document is on. |

## Packages

```
pkg/drive                 the Drive interface, capabilities, Copy, Diff, Drafts, profiles
pkg/drive/icbfsdrive      the icbfs backend, and the side store on an icbfs filesystem
pkg/icbfs                 opening a bucket; creating and administering filesystems
pkg/history               a filesystem's past for a program browsing it (below)
pkg/icbfstest             a throwaway MinIO for tests of programs built on icbfs
internal/acl              the Windows access check
```

## The `Drive` interface

```go
type Drive interface {
    Capabilities() Capabilities

    List(ctx, dir ItemRef, opts ListOptions) (Page, error)
    Stat(ctx, item ItemRef, at At) (Item, error)
    Read(ctx, item ItemRef, at At, rng *Range) (io.ReadCloser, Item, error)
    Write(ctx, path string, body io.Reader, cond Condition, opts WriteOptions) (Item, error)
    Mkdir(ctx, path string, parents bool) (Item, error)
    Move(ctx, from ItemRef, to string, replace bool) (Item, error)
    Delete(ctx, item ItemRef, recursive bool, cond Condition) error

    Versions(ctx, item ItemRef) ([]Version, error)
    Names(ctx) ([]Name, error)
    CreateName(ctx, name string, at time.Time, filesystemWide bool) (Name, error)
    DeleteName(ctx, name string) error
    Trash(ctx, opts TrashOptions) (TrashPage, error)
    Restore(ctx, entry string, opts RestoreOptions) (Item, error)
    Purge(ctx, item ItemRef, allNames bool) error
    Changes(ctx) (<-chan Change, error)
    Identities(ctx, progress func(scanned int)) ([]Identity, error)
    Permissions(ctx, item ItemRef) (Permissions, error)

    SetOrigin(ctx, item ItemRef, o Origin) error
}
```

- An `ItemRef` is a path or an ID.
- An `At` is now, a time, a named version, or a version ID.
- A `Condition` is "only if still this version" or "only if absent".
- Who is acting, and as which profile, comes in the context
  (`drive.WithActor`, `drive.WithProfile`).

**Copy** (within a drive, or between drives) is the library's own:
`drive.Copy(ctx, src, srcID, from, at, dst, to, cond) (Item, error)` reads
from the source, writes to the target, and records where the copy came
from (drive, ID, version) on targets that can keep it. It reads as the
actor's profile on the source and writes as the actor's profile on the
target. Within one drive (the same `Drive` value) it writes a reference
to the source's version (`WriteOptions.SameAs`, below), which on icbfs is
a stub holding no bytes, and streams the bytes only when the drive
answers `ErrRefUnavailable`; between drives it streams them. **Diff** is the library's own too: `drive.Diff(ctx, d, item, from,
to) (string, error)`, a unified diff of two versions of a text file.

**Walking a tree** a folder at a time: `drive.Walk(ctx, d, dir,
WalkOptions{At, Depth, Sort}, fn)` calls `fn(folder ItemRef, items
[]Item)` for `dir` and then for each folder below it, `Depth` levels
down (0, the default, is all; 1 is `dir`'s own items), a folder before
the folders in it, with that folder's items sorted as `List` sorts
(`Sort`: name, modified or size), and none for an empty folder. An
error from `fn` stops the walk and `Walk` returns it. Items, `At` and
permissions are `List`'s: a folder the profile may not list is an item
in its parent's but gets no call, and `dir` itself is `ErrForbidden`.
A drive that is a `drive.Walker` (`Walk(ctx, dir, opts, fn)`; the icbfs
drive is one) holds one folder at a time: what it built for a folder,
the items and what it read to make them, is released before it lists
the next, so a tree of any size is walked in the memory its largest
folder needs. The icbfs drive goes depth first, into a folder's folders
in the order its items are sorted, and keeps nothing of a folder
waiting its turn but its key, its path and, on a primary-Windows
filesystem, the security descriptor its items inherit. For any other
drive `drive.Walk` falls back to one `List` of the whole depth (a page
at a time) and hands `fn` its items grouped by folder, folders in path
order: the same items, but the whole tree in memory at once, and a
folder the profile may not list given as an empty one. `fn` may keep
the items it is given; the walk doesn't. On icbfs, `List` with a depth
is that walk, its items then sorted together and paged.

`WriteOptions.ModTime`, `WriteOptions.Created` and `WriteOptions.Origin`
set a file's modified and creation times at its source and where it was
copied from in the same write, instead of a `SetTimes` and a `SetOrigin`
after it. The creation time stays through later writes; the modified time
is the write's again at the next write without one.

`WriteOptions.App`, `WriteOptions.Mode` and `WriteOptions.WindowsAttrs`
go in that same write too: app data the caller keeps on the item (keys
`<tool>.<name>`, `drive.CheckAppKey`; never `drive.*`, which are the
drive's own; a nil value removes a key), its permission bits, and its
Windows ReadOnly/Hidden/System/Archive bits. A source item locked at its
source is written with mode 0444 (0555 for a folder) and ReadOnly, and
every mount shows it read-only; a mount's own chmod still works. An item
reports them back as `Item.App`, `Item.Mode` and `Item.WindowsAttrs`, to
callers of the library.

**Writing without spooling.** `WriteOptions.Size` is the body's length
when the caller knows it: a download's reported length, a listing's size,
a local file's, an upload's `Content-Length` (`drive.Copy` fills it in). Known, the body goes to the store as it
arrives: one put when it fits one part, else parts straight from the
body with one part in memory at a time, and nothing on disk. A body that
turns out shorter or longer than its size fails the write, which then
writes nothing; another write landing first fails a streamed write
rather than retrying it, as the body can't be sent twice. Checksums the
caller gives are checked once the body has gone by, and a mismatch
erases the version written. Without a size (0), the body goes by tiers
(`drive.NewSpool`, which a mirror uses too: a `Spool` with the body's
size, MD5 and SHA-256, and any other hashes the caller feeds it): read
first into memory up to 2 MiB, or into a temporary file in `CacheDir`
up to 100 MiB; past that, what was read and then the rest go to the
store in parts as they arrive, one part in memory at a time, hashed on
the way. Such a write's checksums are checked at the body's end, before
the upload completes, so a mismatch writes nothing; a body that fails
partway writes nothing either (the upload is aborted; a new file isn't
made at all); and, like a streamed write, it isn't retried when another
write lands first. A drive that
is a `FileWriter` also takes content the caller holds open:
`WriteFrom(ctx, path, content io.ReaderAt, size, cond, opts)` reads parts
from it at offsets as they go up, reads one again if it is retried, and
copies nothing; the caller's checksums are checked before anything is
written. The item that results is the same whichever way the bytes came.

**Writing a reference.** `WriteOptions.SameAs` (a `drive.Ref{ID,
Version, SHA256}`) says the new version's bytes are item `ID`'s version
`Version`, already in the drive. An icbfs drive then writes a stub
naming that version (see architecture.md, Stubs): over an existing file
a new version (`PutRef`), else a new file (`CreateWithRef`, `Parents`
honoured), under the write's `Condition`. The body is ignored and may be
nil, as `Size` is; the times, origin, app keys, mode and content type
apply as on a byte write. It needs the right to read the item named, as
well as the write's own (`ErrForbidden`). A reference to a version that
is itself a stub names that stub's target, so no stub names a stub.
`SHA256` (hex) is optional; with it, or with `WriteOptions.Checksums`,
a version whose recorded checksums differ can't be referenced. A version
that can't be (an item of another drive or filesystem, gone or trashed,
a version not dated in a filesystem that dates them, other checksums)
is `ErrRefUnavailable`, and nothing is written: the caller writes the
bytes. The item returned has the real size, the stub's version id and
the target's checksums. A drive that keeps no references doesn't know
`SameAs` and writes the body, so a caller that can't rule that out gives
the body too; `drive.Copy` gives one it opens only if it's read.

A drive that's a `drive.InfoSetter` (icbfs's is) records all of that on
an existing item in one metadata write and no new version:
`SetInfo(ctx, item, ItemInfo{Modified, Created, App, Mode, WindowsAttrs,
Origin}) (Item, error)`, every field optional. `SetTimes` (a
`drive.TimeSetter`) is `SetInfo` with only the times. It's how a folder
gets its record (`Mkdir` takes none), and how an item copied before its
source's record was passed gets it.

App data is bookkeeping, not a change to the item: writing it moves
neither the modified time nor the changed time (ctime), as an access-time
update or checksums don't. A time or a mode in the same write does move
ctime.

**App objects.** A drive that's a `drive.AppObjects` (icbfs's is;
`Capabilities.AppObjects`) keeps a tool's objects beside the drive, not in
the tree and not about any one item: a mirror's table of the ids its app
keys use, say. `AppObject(ctx, name)`, `SetAppObject(ctx, name, data)`,
`DeleteAppObject(ctx, name)` and `ListAppObjects(ctx, prefix)`; names are
app keys (`<tool>.<name>`, the name part any characters but NUL, `/`
and spaces included), objects are small (4 MiB at most), and
versioned, so a view of the past reads the one current then. Reading one
needs the right to read the drive's root, writing one the right to write
it. No mount shows them.

A drive that's a `drive.ConditionalAppObjects` (icbfs's is;
`Capabilities.ConditionalAppObjects`) conditions those writes as a
file's: `AppObjectVersion(ctx, name)` is the content with the version
read, `SetAppObjectIf(ctx, name, data, cond)` writes only if the object
is still that version (`IfMatch`) or doesn't exist yet (`IfNoneMatch`)
and returns the version written, and `DeleteAppObjectIf(ctx, name,
cond)` deletes only if it is still that version. A condition that
doesn't hold is `ErrPrecondition`, a `PreconditionError` with the
current version, so two tools rewriting one table can't lose each
other's update: read, change, write with `IfMatch`, and on
`ErrPrecondition` read again.

**Locks.** A drive that's a `drive.Locker` (icbfs's is, unless opened
with `NoLocking`; `Capabilities.Locks`) locks files against others'
writes: `Lock(ctx, item, holder, ttl)` takes a whole-file exclusive lock
for `holder`, any string that names who holds it, leased for `ttl`,
without waiting (`ErrLocked` if another holder has it); `Renew(ctx,
lease, ttl)` extends it; `Unlock(ctx, lease)` releases it; a lapsed
lease answers `ErrNotLockHolder`. With `Locks`, `Write`, `Move` and
`Delete` of a locked file are `ErrLocked` unless the context names the
lock's holder (`drive.WithLockHolder`); deleting or moving a folder
refuses if any file in it is locked, before touching any. A tool
writing a set of files it will read back locks them first, with one
holder, writes under that holder, and unlocks.

These are the mount's locks: the same claims, in the file's `.lock`
object, that a Linux mount's `flock` and `fcntl` take and that its
flushes check ([architecture.md](architecture.md#locking)), so a file
locked either way is locked to both, and `fcntl(F_GETLK)` on a mount
reports the drive's holder. Best-effort, as they are there: a lock can
land between a writer's check and its write. A Linux mount with
`-locking=false` neither takes nor honours them, and a Windows mount
never does (WinFsp keeps its locks in its driver). Locking a file takes
the right to write it. Each write on a drive with locks on costs one
read of the file's lock object, as a mount's flush does, and a folder's
move or recursive delete walks the folder and reads every file's below
it; `NoLocking` saves all of it and gives the drive no locks. A
`DeleteAppObjectIf` checks the version and then deletes: the store has
no delete-if-match, so a write landing between the two is deleted with
it, where `SetAppObjectIf`'s write is conditional at the store.

**Source time.** `drive.WithSourceTime(ctx, t)` says the changes made
under ctx happened at t at their source: a mirror copying a source's
history. `Write`, `Mkdir`, `Move`, `Delete`, `SetTimes`, `SetOrigin` and
`Restore` honour it on icbfs. What they write is dated t, so `Versions`,
the trash and views of the past show the source's history; a new item is
created at t, and a file's modified time is t unless `ModTime` says
otherwise.

- Changes come in any order, though oldest first costs least. One dated
  behind its item's current state goes into the past at its date and the
  present stays as it was: a file's current version is put back on top
  (its older versions list where they belong), and a folder's copies from
  that date on gain the change. A time in the future is refused
  (`ErrInvalid`).
- A file's name is in its folder from the time it was written there: a
  version dated earlier than that is listed by `Versions` and read by id,
  not found by path in a view of then. A mirror writes a file at its
  `Created` time, so its name is there from the start.
- The filesystem has to start before the source's history does:
  `Settings.Created` when creating it.
- Dating a change is part of it: a change whose dates can't be recorded
  (the store failing after it took the change's writes) is undone and
  returns the error, so applying it again is safe. From its first change
  under a source time on, a filesystem dates every version of its items,
  ordinary writes too.

**Corrections.** A past the source got wrong (a date, a version that
shouldn't be there) is put right by the caller, with a drive that's a
`drive.FolderHistorian` and a `drive.FileHistorian` (icbfs's is both):

```go
h, err := fh.FolderHistory(ctx, drive.ByPath("/Project"))  // every state, oldest first
err = fh.ReplaceFolderHistory(ctx, drive.ByPath("/Project"), states, drive.Condition{IfMatch: h.Version})

f, err := fh.FileHistory(ctx, drive.ByPath("/Project/brief.txt"))  // every version, newest first by date
err = fh.ReplaceFileHistory(ctx, drive.ByPath("/Project/brief.txt"), []drive.FileState{
    {At: t1, Version: f.Versions[1].ID},                 // kept: copied on the server, nothing downloaded
    {At: t2, Content: body, Info: drive.ItemInfo{…}},    // new
}, drive.Condition{IfMatch: f.Version})
```

- `FolderHistory` is the folder's state at each time it changed (`At`,
  and its entries' names, ids and types), and `Version`, its state now.
  `ReplaceFolderHistory` erases the folder's history (its blocks' and its
  attributes') and writes the states in its place, oldest first; the last
  is the folder now, which may differ from before. Each state's attributes
  are the folder's now with the state's time as its modified time (a
  folder's modified time is its entries'). Items aren't touched: an entry
  names an existing item by id.
- `FileHistory` is the file's versions and its current version's id.
  `ReplaceFileHistory` erases the file's history (its content's and its
  attributes') and writes the states in its place; a state keeps an
  existing version or gives new bytes, with its record then (`Info`; a
  zero `Modified` is `At`). Streams and the file's name are left as they
  are.
- Both fail with a `PreconditionError` if the item has changed since
  `Version`; the caller makes no other change to it while they run.

### Mirroring a source: `drive.Mirror`

A sync daemon keeps a drive matching a source of documents (another
document store, say). `drive.NewMirror(d, sourceDrive)` does the
bookkeeping, keyed by each item's origin (the source drive and the item's
id there), so the daemon only says what each source item is now:

```go
m := drive.NewMirror(d, "webdav:docs")
applied, err := m.Apply(ctx, drive.SourceItem{
    Origin: drive.Origin{ID: id, Version: "4.0", Path: srcPath},
    Path:   "/Reports/brief.docx", Type: drive.TypeFile, ModTime: modified, Created: created,
    Open:   func(ctx context.Context) (io.ReadCloser, error) { return download(ctx, id) },
})
removed, err := m.Remove(drive.WithPass(ctx, passID), id) // to the trash
item, trashed, found, err := m.Known(ctx, id)              // what the drive holds
n, err := m.Undo(ctx, passID)                              // a bad pass, undone
```

| the drive holds for the source item | `Apply` |
|---|---|
| nothing | writes it (`created`), its times and origin in the write |
| it, same version | nothing (`unchanged`); the content isn't downloaded |
| it, same version, another record (times, app keys, mode, attributes) | sets it (`retimed`): one write, no download, no new version |
| it, another version | a new version (`updated`) |
| it, at another path | moves it (`moved`), then writes only if the version differs |
| it, in the trash | restores it, history and all (`restored`), then as above |
| nothing, and `FoldInto` names a live item with the same bytes | folds it into that item (`folded`), and moves the item to `FoldPath` if set (`moved`) |
| it, folded into another's item, and the fold holds | records a new version (`folded`), moves to `FoldPath` (`moved`), or nothing (`unchanged`) |
| it, folded, and the fold doesn't hold | drops the alias (`unfolded`), then as for nothing |

`m.InSourceTime()` makes the mirror write the source's history in the
source's time (`WithSourceTime`): an item is created at its `Created` time
(else its `ModTime`), a new version written at its `ModTime`, a move made
at its `Changed` time, and `Remove` deletes at the context's source time,
which the daemon sets to when the source deleted it. The daemon applies a
source's changes oldest first.

`Apply` returns an `Applied`: the item, and the actions it took. A
`SourceItem` carries, besides its content, what the mirror records on the
item: `ModTime`, `Created`, `Changed`, `App`, `Mode`, `WindowsAttrs`. All
of it goes in the one metadata write of a create or a new version (on
icbfs a new file is its content and its `.metadata`, each written once), and
on the no-content path (`retimed`) in one `SetInfo`, only what differs;
an item is `unchanged` only when none of it differs, and then nothing is
written. That needs a drive that's an `InfoSetter`; on one that's only a
`TimeSetter` the times go through, and app data, mode and attributes are
`not_supported`. A directory is made with `Mkdir`, then given its record
and origin in one write.

- `Open` is called only when the bytes are needed: never for a move, a
  restore of the version held, an item already up to date, a new
  file whose path is taken, or a source hash the mirror knows (below).
  A new file is written on the condition that its path is free
  (`IfNoneMatch`), which the drive checks before it reads the content:
  the mirror opens the source at the drive's first read of the body, and
  looks at the path only if it's taken.
- **Bytes the drive already holds are a stub, not a second upload.**
  Before it writes a version, the mirror reads the source's body to its
  end (a `Spool`: in memory up to 2 MiB, else a temporary file up to
  100 MiB), its SHA-256 taken on the way, then writes, in this order:
  1. the same size and SHA-256 as the item's own current version: a
     stub at that version (`WriteOptions.SameAs`). An identical
     consecutive version still records the source's new version, at its
     time;
  2. the same as a version in the mirror's hash map (a twin, elsewhere):
     a stub at that version;
  3. else the bytes: served to the drive's read from the spool when it's
     in memory; from its file, a second write under the same condition,
     by `WriteFrom` on a drive that's a `FileWriter`, else by `Write`.

  A stub, too, is a second write: the body the drive first reads stops
  its write once the spool shows the bytes are known.

  A body past 100 MiB isn't held: the drive is served it as it arrives,
  for its own write of unknown length (on icbfs, a multipart upload),
  and the mirror hashes it on the way. Its hash is known only at its
  end: one the item or the map has fails the drive's read there, in
  place of the end, so the upload is aborted and nothing of it is
  written (no version, no `.metadata` change, no new file); the stub is
  written instead. A drive that keeps no references then reads the
  source again. (`drive.SpoolInMemory` and `drive.SpoolInFile` are the
  mirror's thresholds.)

  A stub the drive refuses (`ErrRefUnavailable`, `ErrForbidden`: the
  version erased since, say) drops the map entry and writes the bytes.
  The spool goes with every stub as its body, so a drive that keeps no
  references writes the bytes. Empty content is always written.
- **The hash map** (the content map: `m.ContentMap()`, a `ContentMap`) is
  SHA-256 → `HashEntry{ID, Version, Size}`, one version per content (of
  several, the least by item id, then version), and a source's own hash
  (`Hash{Kind, Value}`) → SHA-256. Every write the mirror makes, and
  every file it reads back (found, restored, moved, adopted, `Known`), is
  added by its recorded checksum. A `ContentMap` answers for one content
  at a time and never gives the whole map, so it can live on disk:
  `Lookup(ctx, sha)`, `LookupSource(ctx, hash)`, `Add(ctx, sha, entry)`,
  `AddSource(ctx, hash, sha)`, `Drop(ctx, sha, entry)` (only if it's
  still that entry), `Count(ctx)` and `Rebuild(ctx)`, each with an error
  that is the map's own (its store failing), and the mirror fails the
  write that met it. SHA-256s are compared in lowercase. By default the
  mirror's map is a `HashMap` in memory (`m.Hashes()`;
  `HashMap.ContentMap()` is it as a `ContentMap`, `HashMap.Len()` its
  count); `m.WithContentMap(c)`, before the mirror's first use, gives it
  another, and `m.Hashes()` is then nil.
  `m.RebuildHashes(ctx)` rebuilds the map from the drive's live
  files with this source's origin, every version with a recorded SHA-256
  (none recorded: skipped, not computed), keeping the source hashes
  whose SHA-256 is still there. It walks the drive a folder at a time
  (`drive.Walk`), asking for a folder's files' versions 8 at a time, all
  read before the next folder, and streams each version into the map's
  `Rebuild` (a `ContentMapRebuild`: `Add`, never two at once, then
  `Commit`, or `Abandon`), so it holds one folder's items and no map of
  its own; the map is the same whatever order the versions come in. The
  map is as it was until the commit, which replaces it; a `HashMap`'s
  rebuild holds the new map beside the old until then.
  Cancelling `ctx` stops it between items with `context.Cause(ctx)`; on
  any error the rebuild is abandoned and the mirror's map is as it was.
  `m.OnRebuildProgress(func(items, files int))` has it report as it goes,
  so a daemon can show the rebuild is moving: `items` walked so far
  (files and folders), `files` of the source's whose versions have been
  read; called on the goroutine that called `RebuildHashes`, never two
  at once, after each folder and every 256 files within one. A daemon
  with the `HashMap` keeps it between runs with `m.WithHashStore(s)`,
  `m.LoadHashes(ctx)` and `m.SaveHashes(ctx)` (`ErrInvalid` with another
  `ContentMap`); a `HashStore` is `LoadHashes(ctx) ([]byte, error)`
  (nil: none kept) and `SaveHashes(ctx, data) error`. A kept map that
  isn't one is `ErrInvalid`, and the map is left empty to rebuild.
- **A source's own hash.** `SourceItem.Hash` and `SourceItem.Size` are the
  source's hash of the content and its size, if its listing gives them.
  One the map has, at that size, is a stub without opening the source;
  if the drive refuses it, the source is opened and the bytes go as
  above. The mirror computes a source's kind of hash as it spools (md5,
  sha1 and sha256 in hex it knows; `m.HashKind(kind, newHash, encode)`
  teaches it another) and records what it computed, never the source's
  word alone.
- The trash is the undo. An item the source deletes and brings back with
  the same id (a recycle bin, a folder shared again, a listing that came
  back short) is restored, not copied again; and `Undo` restores
  everything one pass removed. A daemon needn't cap how much a pass may
  remove.
- A path taken by an item not copied from that source item is refused
  (`ErrNotMirrored`); a directory there is adopted, and so is an item at
  the path that carries the source item's origin but has no origin record.
- Two items claiming one source item (a copy made twice): the newest
  claim is the one the mirror works on.
- **Folding.** A source that lets two items share a name in one folder
  says so with `SourceItem.FoldInto`: the id of the older item with the
  same name (case and all) in the same folder. If the drive holds that
  item live, as its origin, with the same SHA-256 and size (the source's
  hash when the map knows it, else the bytes, spooled), `Apply` folds the
  newer into its item: an `Alias{ID, Version, Path, Created, Copied,
  SHA256, Size}` is added to its `Origin.Aliases` (on icbfs, with an
  origin record marked an alias), and nothing else is written. The
  `Applied.Item` is that item. `SourceItem.FoldPath`, if set, is where a
  folded item belongs: the item is moved there, once, its history and
  origin as they are; without it, it stays where it is. The origin's own
  `Apply` keeps the item's aliases, and with a `FoldPath` keeps it there.
  - `Known`, and `FindByOrigin`, of an alias's id give the item with
    `Item.Alias` set to the id asked, after the items whose origin it is.
  - A fold holds while the name, folder and bytes agree. An `Apply` of an
    alias whose `FoldInto` is gone or names another item, whose new
    version's bytes differ, or whose item's bytes have changed, drops the
    alias and its record (`unfolded`) and makes it an item of its own at
    its own path (`created`): a stub of a version the drive has, else the
    bytes (an alias's own unchanged version needs no download).
  - `Remove` of an alias drops only the alias. `Remove` of an item's
    origin while it has aliases hands the item to the oldest of them
    (`Alias.Created`, the earliest; none given, after those that have
    one; then the order folded): its id, version and path become the
    origin's, and the rest stay aliases. The item isn't trashed, and keeps
    its name and its history; `Undo` doesn't bring the old origin back.
- Finding a source item is a lookup: the destination drive must be a
  `drive.OriginFinder` (`FindByOrigin`; on icbfs, an origin record per
  item, and a pointer from each trashed item to its entry). A drive that
  isn't one is refused: `NewMirror` keeps its signature, the mirror's
  `Err()` says so (`ErrNoOriginFinder`), and `Known`, `Apply`, `Remove`,
  `Undo`, `RebuildHashes`, `LoadHashes` and `SaveHashes` return that error
  without touching the drive. There is no search: a listing of the whole
  drive per lookup grows with the square of the drive's size.
- Applying in parallel: on icbfs, items made or removed under one folder
  contend on that folder's block, since each is a compare-and-swap of it.
  Of several at once, one lands and the rest read the block again and
  retry (with a short random pause, up to 20 times), so siblings cost
  extra rounds but all land. Items under different folders don't contend
  at all. A daemon can run applies across folders as wide as it likes;
  under any one folder, a handful at once is the useful most, and the
  retries are what bounds it, not correctness.
  (`TestCreatesInParallel` shows both halves.)

### Capabilities

Every drive reports what its backend can do. An operation the backend
can't do answers `not_supported`, so a client can hide it. The icbfs
backend has them all:

| capability | meaning | icbfs |
|---|---|---|
| `ids` | IDs are stable across renames | yes |
| `versions` | a file's older versions | yes |
| `asOf` | the tree at a past time | yes |
| `names` | named versions | yes |
| `trash` | deleted items can be listed and restored | yes |
| `purge` | permanent delete | yes |
| `conditionalWrite` | a write only if still this version, or only if absent | yes |
| `events` | a change stream | yes |
| `origin` | a copy keeps where it came from | yes |
| `permissions` | `windows`, `posix`, or none | the filesystem's primary mode |
| `diff` | `computed` or `native` | computed |
| `appObjects` | a tool's objects beside the drive | yes |
| `conditionalAppObjects` | app object writes conditioned on the version read | yes |
| `locks` | whole-file exclusive leased locks; writes refuse locked files | yes, unless opened with `NoLocking` |

## Permissions

There are two checks, in order.

1. **The host's check** gates the action. Each operation names the
   permission it needs (`x-permission` in the spec). The host checks it
   against the actor's roles, and refuses with not-found when the actor may
   not learn the drive exists.
2. **The item's own permissions**, checked as the actor's profile, by the
   filesystem's primary mode, never mixing the two:
   - **Windows:** the item's security descriptor (SDDL) against the
     profile's SIDs. The first entry that names a right decides it, the
     owner keeps READ_CONTROL and WRITE_DAC, and generic rights are mapped.
     An item with no descriptor of its own takes its nearest ancestor's.
     New items get the parent's inheritable entries (OI, CI, NP, IO,
     CREATOR OWNER), owned by the profile.
   - **POSIX:** mode bits, owner and group against the profile's uid and
     gids.

An actor without a profile on the drive is refused with `no_access`, and
so is a profile of the other kind (a Windows profile on a primary-POSIX
drive) unless it's `ByMode`.

| permission | operations |
|---|---|
| `drive.read` | list, stat, content, versions, names, as-of reads, diff, trash list |
| `drive.write` | write, mkdir, move, copy into, publish a draft, restore a version |
| `drive.delete` | delete (to the trash) |
| `drive.restore` | restore from the trash |
| `drive.purge` | permanent delete |
| `drive.name` | create and delete named versions |
| `drive.permissions.read` | the identities scan, an item's ACL |
| `bucket.read` | list and describe a bucket's filesystems |
| `bucket.admin` | create, resize and archive filesystems |
| `bucket.prune` | prune a filesystem |

Whether an actor may write is whether it holds `drive.write`. The one
switch is `icbfsdrive.Config.ReadOnly` (`readOnly` on a standalone
drive): every change through that drive fails with `read_only`, whatever
the actor's permissions, for a filesystem something else writes (a
mirror's) and users may only read.

A program that owns a drive, a mirror daemon writing its own filesystem,
a sync engine, an administrative tool, acts as the system:
`drive.AsSystem(ctx, actor)` is a context with the `System` profile and
the actor's name for the records operations leave. Never for a user's
request, which gets the user's own profile.

A trashed item has no directory left to check against, so the drive's
root is checked instead: reading its versions needs read access there, and
purging it needs write access there.

## Versions

Each content write is a new version. Its `time` is when it was stored,
or, for one a mirror wrote in source time, when it came to be at the
source; `stored` is always when it was stored. Renames,
moves and permission changes don't make versions, so renaming a document
doesn't make an open editor see a conflict.

```json
{"id": "0000-01a2…", "versions": [
  {"time": "2026-10-12T15:04:05.214Z", "stored": "2026-10-12T15:04:05.214Z", "version": "3f5e…",
   "size": 4211, "current": true, "names": ["q3-signoff"]},
  {"time": "2026-10-12T14:51:40.002Z", "stored": "2026-10-12T14:51:40.002Z", "version": "a19d…", "size": 4102}
]}
```

- `version=<id>` fetches a specific version in one store call. A time means
  listing the file's versions first. `version=` is a named version when the
  drive has a name of that value, and a version ID otherwise.
- A write with a `Condition` of a version ID lands only if the file is
  still that version; otherwise it fails with a precondition error that
  carries the current version. The other condition is "only if absent".
- Precision is the store's: MinIO keeps milliseconds, and AWS S3 keeps
  seconds. Two saves in one second on S3 share a time, but their IDs still
  tell them apart.
- A file the library creates starts with one version, its content.

**Checksums.** Each version can have an MD5 and a SHA-256 (`checksums`,
hex), on the item, on each version, and from `Checksums` (`drive.Checksummer`
), which computes and keeps them for any
version that hasn't any.

- A write through the library computes both as its bytes go by. A mount
  writing a file in one piece gets them at its flush; a mount's part-edit
  of a big file (a multipart write) doesn't, until they're asked for, not
  to read gigabytes for a few bytes.
- `WriteOptions.Checksums` (`X-Drive-MD5`, `X-Drive-SHA256`) are what the
  caller knows them to be: a mismatch fails with `ErrChecksum` and writes
  nothing.
- They're kept in the item's `.metadata`, by the version's ETag. Recording
  them isn't a change to the item: its ctime, its versions and its past
  are as they were.

**As of a time.** `asOf=<time>` on `list`, `stat` and `content` shows the
drive read-only as it was then.

- A time before the filesystem existed is not found.
- A time in the future, by the store's clock, answers 400. A time up to two
  seconds ahead is waited for.

**Named versions.**

- `Names` lists the drive's names and the filesystem-wide ones. A
  sibling drive's names are not shown.
- `CreateName(name, at, filesystemWide)` creates one. With a zero time,
  the time is the store's timestamp for writing the name, so everything
  finished before the call is included.
- `DeleteName` deletes one. Names are never moved.
- A file version carries a name in `versions` when it was the file's
  current version at that name's time.

Mounts read names too: `icbfs mount -as-of q3-signoff`.

**Browsing the past: `pkg/history`.** A program that moves through a
filesystem's history (a slider over time, say) opens it with
`history.Open(ctx, history.Config{Store, Filesystem, Root, CacheDir, TTL, TokenCommand})`
(a store configuration, not an open store; `CacheDir` and `TTL` default to
the user's cache directory and 30 days; `TokenCommand`, for an Azure
store, is a program giving tokens in place of the key, as the mount's
`-azure-token-command`, [mount.md](mount.md)) and asks, as the profile in
each call's context:

- `List(ctx, dir, at)`: a directory as it was at a moment (now, for the
  zero time);
- `Versions(ctx, item)`: a file's versions, by id even once it's in the
  trash;
- `Search(ctx, query, limit)`: names in the tree now and in the trash. Each
  `Hit` has the item's id, path, name, type, when it last changed (or was
  deleted), whether it's `Deleted` (and its `TrashID`), and `See`, a moment
  to see it at: just before a deleted one went, the zero time for one
  that's there now. `Results.Truncated` says the limit cut the hits short;
- `Span(ctx)`: from the filesystem's creation to now, by the store's
  clock.

It reads through the history cache as-of mounts share (by default in the
user's cache directory, kept 30 days), so a directory listed at some
moments is listed at them again with no store requests, in later runs
too. A change to the past (a purge, a mirror writing what happened
earlier) is noticed within 30 seconds (`CheckPast`), plus up to a second
for one made through another drive, which signals at most once a second;
`PastChanges` counts
them, for a caller keeping listings of its own. `IsNotFound` tells a
path or item that wasn't there at that moment, and `Close` closes the
cache.

## Opening drives and filesystems in Go

```go
store, err := pkgicbfs.Open(pkgicbfs.StoreConfig{Kind: "s3", S3: pkgicbfs.S3{...}})
d, err := icbfsdrive.New(ctx, icbfsdrive.Config{
    Store: store, Filesystem: "docs", Root: "/", ID: "docs", CacheDir: dir})
defer d.Close()
```

- `pkg/icbfs` opens a store (`Open`, or `OpenS3` and `OpenAzure`; an
  Azure container with a token credential the host holds rather than the
  account's key, `OpenAzureWithCredential`; either kind with an
  `*http.Client` of the host's own sending every request,
  `OpenWith(c, Options{HTTPClient: ...})`, for a host that decides which
  addresses its process may connect to) and administers its
  filesystems: `CreateFilesystem`, `ListFilesystems`,
  `FilesystemInfo` (the settings, from the master block alone),
  `DescribeFilesystem` (with the bytes used: a listing of the
  filesystem, summed a page at a time), `Resize`, `Archive` and
  `Prune` (archived filesystems only). `DefaultSettings(name)` is a
  filesystem with `icbfs-cli fs create`'s defaults (primary-POSIX, 100 GiB
  declared, root mode 0755), to change what's needed and create.
  `ParseAsOf` reads a moment as the mounts' `-as-of` does, and
  `CheckVersionName` says whether a name can name a version.
  `WatchMinIO` is below, under change events.
- `pkg/clicmd` and `pkg/winfspcmd` are the `icbfs-cli` and
  `icbfs-winfsp` commands as packages, each a `Main(args, newStore)`,
  and `pkg/storeflags` the store flags they take: `storeflags.Default`
  is this module's, and a host with a store of its own, a credential it
  holds, say, implements `storeflags.Store` and builds the same commands
  around it. `pkg/tokencmd` is a `TokenCredential` backed by a program
  the mount runs, `-azure-token-command`'s (the protocol is in
  [mount.md](mount.md)).
- `icbfsdrive.Config` names the filesystem, the drive's root directory in
  it, and the drive's registry `ID` (recorded in the origin of copies made
  from it). `History` is a history cache to share with other views; without
  one the drive opens a temporary one in `CacheDir`, which `Close` removes.
  `ReadOnly` refuses every change (see Permissions). `TrustFor` is how
  long the drive uses a folder it has read without asking the store again:
  for a daemon that is its filesystem's only writer (a mirror's), a walk
  down a path it walked a moment ago then costs nothing per folder. At 0,
  the default, each folder on the way is checked, two conditional reads
  with no bodies when it hasn't changed. The drive's own changes are seen
  at once either way; changes made elsewhere (a mount, another drive),
  after at most `TrustFor`. `DirCacheBytes` bounds the folders it keeps
  so, by an estimate of their bytes (each folder's first directory block
  and `.metadata`); past it the least recently used go, and a folder
  read again later is read from the store. The default (0) is 4 MiB
  by that estimate (`icbfsdrive.DefaultDirCacheBytes`), up to about 7
  MiB of heap (the estimate measured at 0.6 of it): at 4 to 11 KB a
  folder, the 600 to 1,000 folders last walked, a path's ancestors
  always among them; with no bound in bytes a walk of every file (a mirror's
  `RebuildHashes`) kept every folder of the tree. `Filesystem` returns
  the drive's icbfs filesystem.
- `icbfsdrive.OpenSideStore(ctx, store, name)` opens a side store,
  creating its filesystem the first time.
- `pkg/icbfstest` is for tests of programs built on icbfs: `Store(t)` is
  a fresh bucket on a throwaway MinIO in Docker, and `Start(t)` also
  returns its store configuration, for code that opens a store itself.

## Operations

Items are named by an `ItemRef`, a path from the drive's root or an ID.
Paths are looked up case-insensitively on primary-Windows filesystems,
and exactly on primary-POSIX ones. FIFOs, sockets, devices, and anything
the profile may not see are left out of listings.

### Reading

- `List` lists one directory, with depth, a page limit and cursor, a
  sort, and an `At`. Each `Item` has its name, path, ID, type (file,
  dir, symlink), size, content type, current version (time and ID),
  modified, changed and created times, checksums when computed, and
  whether anyone has a draft of it.
- `drive.Walk` gives a tree's items a folder at a time, in the memory of
  its largest folder on a `drive.Walker` (above, "Walking a tree").
- `Stat` is one item, with every path to it (hard links), its parent,
  its owner, and the actor's effective rights on it: read, write,
  delete, change permissions.
- `Read` streams a version's bytes, or a range of them.
- `Versions` lists a file's versions; `Checksums` (on a
  `drive.Checksummer`) a version's MD5 and SHA-256, computing and keeping
  them if they weren't; `drive.Diff` a unified diff of two versions of a
  text file.

### Writing

- `Write` makes the body a file's content, with a `Condition` (still
  this version, absent, or none), `parents` to create missing directories,
  and the checksums the caller knows: if what arrived doesn't match,
  nothing is written. A body past the filesystem's max file size fails.
- `Mkdir`, `Move` (the item's ID doesn't change; `replace` takes a taken
  name), `drive.Copy` (within the drive or to another, from a version, a
  named version or a time).
- `Delete` moves the item to the trash; `recursive` deletes a non-empty
  directory as one trash batch. A `Condition` is honored.
- Restoring a version is a `Write` of that version's content: it becomes
  current again, as a new version.

### Trash

A delete from the library or from any mount records a trash entry when a
file's last name goes or a directory is removed. An entry holds the ID,
name, original path, when, by whom, the last version and size, and the
item's origin (where it had been copied from, as on an item) if it had
one. Nothing expires: an entry stays until the item is purged.

- `DeletedAt` is when the item was deleted: under `WithSourceTime`, the
  source's time. `Stored` is when the entry was written, by the store's
  clock (the entry record's Last-Modified, to the second), whatever
  `DeletedAt` says, in a listing and in a lookup by origin alike: what a
  mirror that dates its removals in source time can compare with its own
  sync point. The stored record is as before; `Stored` is read with it.

- `Trash` lists deleted items, newest first, optionally only those from
  under a directory. A trashed item's versions and content can be read
  before restoring it.
- `TrashOptions.OriginDrive` keeps only entries whose item had been
  copied from that drive, and `OriginID` only from that item there. A
  mirror finds this way what it trashed when its source brings an item
  back with the same id, restores it, then writes a new version only if
  the source's version differs.
- `Restore` takes `RestoreOptions`: `To`, `Parents` and `Replace`.
  - Without `To`, the item goes back to its original path.
  - A taken name is refused.
  - Restoring a directory restores its whole batch.
  - A restored item keeps its origin and every version.
- A file that still has another name (a hard link) was never deleted, so it
  isn't in the trash.

### Permanent delete

`Purge` permanently deletes a live or trashed item. It erases:

- every version of its content, metadata and stream objects;
- its trash entry;
- every user's drafts of it;
- for a directory, everything under it, including its own blocks.

What remains:

- The name stays in old versions of the parent directory, so an as-of
  listing still shows it, but it can't be opened.
- The host's own audit log, if it keeps one.

A file with other names is refused unless `allNames` is given.

### Drafts

An editor's autosave goes to drafts (`drive.Drafts`, on a side store),
not to versions.

- `Save` keeps a body for one user and item, with the version it was
  based on.
- `Get` returns the user's draft and its base version.
- `Publish` makes the draft the file's content, if the file is still at
  the base version. Otherwise it fails with both versions; `force`
  overwrites anyway.
- `Discard` drops the draft.

Drafts live in the side store, one object per user and file. Publishing or
discarding a draft removes its old versions too, so autosaves don't pile
up.

A registered bucket can have a side store of its own: a filesystem in that
bucket, so its drives' drafts stay in the same storage as their documents.
Every other drive uses the deployment's side store.

### Permissions

- `Identities` scans every ACL (or every owner and group) on the drive,
  reporting progress, and lists every SID or uid/gid found, with how many
  items each appears on. icbfs holds SIDs, not names, so the host
  resolves names its own way.
- `Permissions` returns one item's security descriptor (SDDL, and the
  ancestor it's inherited from when it has none of its own), or its
  owner, group and mode.

### Change events

`Changes` is a channel of changes.

- Each carries the directory (path and ID) that changed, where known;
  otherwise it is a bare change.
- It carries the library's own writes.
- It can also carry changes made elsewhere, such as through mounts, as
  bare changes: `pkg/icbfs.WatchMinIO` turns MinIO's bucket
  notifications for a filesystem into wake-ups (a burst of writes is one),
  and `icbfsdrive.Drive.Notify` takes them. A drive on a directory gets
  wake-ups for its whole filesystem.

### Storage administration

`pkg/icbfs` administers a bucket's filesystems, above under opening
drives: list, describe (primary mode, max file size, declared size, used,
archived, created), create (the root starts out owned by the creating
profile, with full control), resize (the declared size is the only
setting that can change), archive (read-only from then on) and prune
(archived filesystems only, erasing every object and version; it can't
be undone).

## Errors

The library's errors are typed, and a host maps them as it likes:
`ErrNotFound` (no such drive, item, version or name, or the actor may not
see it), `ErrForbidden` (allowed to see, not to do this), `ErrNoAccess`
(no profile on this drive), `ErrNotSupported`, `ErrExists`,
`ErrNotEmpty`, `ErrNotDir` and `ErrIsDir`, `ErrHasLinks` (purge),
`ErrPrecondition` (a stale version; a `PreconditionError` carries the
current one), `ErrInvalidName`, `ErrInvalid`, `ErrChecksum`,
`ErrRefUnavailable` (a `SameAs` the drive can't reference; nothing was
written), `ErrTooLarge`, `ErrReadOnly` (an as-of view, a read-only drive or an
archived filesystem), `ErrBusy` (write contention exhausted the
retries), `ErrLocked` (another holder's lock on the file) and
`ErrNotLockHolder` (the lease lapsed and the lock is gone or another's).

## Consistency

- Writes are compare-and-swap, as they are from mounts.
- A mount's unflushed writes are visible only on that machine until the
  file is closed there.
- A move between directories is a remove then an insert, so a listing made
  in between can show the item in neither directory or in both.

## Not supported

- Document conversion, thumbnails, previews, search, and real-time
  co-editing.
- Editing ACLs through the library; Windows mounts can do that.
- Alternate data streams. Byte-range and shared locks: the library's
  locks are whole-file and exclusive.
- Several hosts writing one drive at once has not been designed for.
