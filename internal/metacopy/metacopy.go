// Package metacopy is the local copy of one filesystem's metadata
// (interloc's docs/STATES.md section 16, rows MC-1 to MC-40): one SQLite
// file a filesystem, given a place by the program that opens the drive,
// holding a row for each object of the filesystem the program has read.
// A row is the newest version the copy knows of a key (or that the key
// has no current version), its body when it is small metadata, never a
// file's content, and its mark: Confirmed when the row's term is the
// file's term, Not confirmed otherwise.
//
// Core has no clock: a mark ends by an input, a write or a check, never
// by time. The copy is only a copy: the file can be deleted at any time.
package metacopy

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" database/sql driver, pure Go
)

// Layout is the file's layout: a file of another layout is set aside
// (MC-3).
const Layout = "1"

// DefaultBodyLimit is the largest body kept (MC-18): larger objects are
// kept as facts only.
const DefaultBodyLimit = 1 << 20

// DefaultCacheKiB is the database's page cache, in KiB (MC-40).
const DefaultCacheKiB = 2048

// Stamp names what a file is a copy of: the store, the filesystem's id
// and name (its root key), and the layout. An open finding another stamp
// sets the file aside (MC-3).
type Stamp struct {
	Store      string
	Filesystem string
}

func (s Stamp) String() string { return s.Store + "\x00" + s.Filesystem + "\x00" + Layout }

// Options are an open's settings.
type Options struct {
	// BodyLimit is the largest body kept; 0 is DefaultBodyLimit.
	BodyLimit int64
	// CacheKiB is the page cache; 0 is DefaultCacheKiB.
	CacheKiB int
	// Notify is told, once each, that the copy was refused (MC-6), turned
	// itself off (MC-8), or failed to keep a row (MC-9). It may be nil.
	Notify func(msg string)
}

// ErrRefused is an open of a file another process holds (MC-6).
var ErrRefused = errors.New("metacopy: the copy's file is held by another process")

// Row is one object as the copy holds it.
type Row struct {
	Key          string
	Gone         bool // the store said the key has no current version (MC-16)
	VersionID    string
	ETag         string
	Size         int64
	LastModified time.Time
	Metadata     map[string]string
	Body         []byte
	HasBody      bool
	Confirmed    bool
}

// Copy is one open copy, shared by every open of its filesystem in this
// process (MC-5).
type Copy struct {
	path  string
	db    *sql.DB
	lock  *os.File
	opts  Options
	refs  int
	stamp string

	mu           sync.Mutex
	term         int64
	prevTerm     int64 // the term the last run left: "trust what you hold" (1c, MC-31)
	off          bool  // turned itself off (MC-8)
	full         bool  // the copy's disk was full at a write: everything is refused for this open (MC-9)
	told         map[string]bool
	seqAll       uint64            // moved by "forget everything" and an erase by prefix
	seq          map[string]uint64 // a key's sequence number: moved by a write or a forget (MC-21, MC-32); held only while something is under way for the key (MC-40)
	reading      map[string]int    // the reads under way, which hold their key's sequence number (MC-40)
	bulk         int               // the bulk passes under way, which hold every key's (MC-34, MC-40)
	inFlight     map[string]int    // the writes under way (MC-21)
	wasConfirmed map[string]int    // writes under way of a row that was Confirmed (MC-22, MC-38)
	failures     int64             // writes that met a full disk (MC-9)

	// onWrongMark, if set, is told of each key held Confirmed that had
	// changed (MC-38): T106-1d counts it and tells the program. Set with
	// SetWrongMarkHook.
	onWrongMark func(key string)

	// failRow, in tests, fails the next row writes as a full disk would.
	failRow func(key string) error
	// failLower, in tests, fails the writes that lower a mark (a row's
	// term, or the file's: key ""), as a full disk would.
	failLower func(key string) error
	// failErase and failCommit, in tests, fail an erase's delete and a bulk
	// page's commit as a full disk would.
	failErase  func(key string) error
	failCommit func() error
}

var (
	openMu sync.Mutex
	opened = map[string]*Copy{}
)

// FileName is the copy's file for a filesystem in dir.
func FileName(dir string, s Stamp) string {
	return filepath.Join(dir, "icbfs-copy-"+safe(s.Filesystem)+".db")
}

func safe(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			b[i] = '_'
		}
	}
	return string(b)
}

// Open opens the copy of the filesystem s names in dir, making it if it
// isn't there (MC-2), setting aside a file of another stamp or one that
// can't be read (MC-3), and sharing one copy among every open in this
// process (MC-5). Another process's file is ErrRefused (MC-6): the caller
// works as Off. Each Open is matched by a Close.
func Open(dir string, s Stamp, opts Options) (*Copy, error) {
	if opts.BodyLimit <= 0 {
		opts.BodyLimit = DefaultBodyLimit
	}
	if opts.CacheKiB <= 0 {
		opts.CacheKiB = DefaultCacheKiB
	}
	path := FileName(dir, s)
	openMu.Lock()
	defer openMu.Unlock()
	if c := opened[path]; c != nil {
		if c.stamp != s.String() {
			return nil, fmt.Errorf("%w: %s", ErrOtherStamp, path)
		}
		c.refs++
		return c, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		stopIfFull(path, err)
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		stopIfFull(path, err)
		return nil, err
	}
	if err := tryLock(lock); err != nil {
		lock.Close()
		if opts.Notify != nil {
			opts.Notify("the local copy " + path + " is held by another process: working without it")
		}
		return nil, ErrRefused
	}
	c := &Copy{path: path, lock: lock, opts: opts, refs: 1, stamp: s.String(),
		told: map[string]bool{}, seq: map[string]uint64{}, reading: map[string]int{}, inFlight: map[string]int{}, wasConfirmed: map[string]int{}}
	if err := c.openFile(); err != nil {
		if stopIfFull(path, err) {
			// A full disk at the open stops the program too: a good file is
			// not set aside for it.
			c.closeDB()
			unlock(lock)
			return nil, ErrDiskFull
		}
		// MC-3: set aside, at most one kept, and a new one made.
		c.closeDB()
		aside := path + ".aside"
		os.Remove(aside)
		os.Rename(path, aside)
		os.Remove(path + "-wal")
		os.Remove(path + "-shm")
		if err := c.openFile(); err != nil {
			stopIfFull(path, err)
			c.closeDB()
			unlock(lock)
			return nil, err
		}
	}
	opened[path] = c
	return c, nil
}

func unlock(f *os.File) {
	unlockFile(f)
	f.Close()
}

func (c *Copy) closeDB() {
	if c.db != nil {
		c.db.Close()
		c.db = nil
	}
}

// openFile opens the file and checks its stamp; an error means set it
// aside. An open moves the term, so no row counts as Confirmed (MC-4).
func (c *Copy) openFile() error {
	db, err := sql.Open("sqlite", "file:"+c.path+fmt.Sprintf("?_pragma=cache_size(-%d)&_pragma=busy_timeout(5000)", c.opts.CacheKiB))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1) // MC-40: one connection a file
	c.db = db
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS rows (
	key TEXT PRIMARY KEY, gone INTEGER NOT NULL, version TEXT NOT NULL, etag TEXT NOT NULL,
	size INTEGER NOT NULL, mtime INTEGER NOT NULL, md TEXT NOT NULL, body BLOB, hasbody INTEGER NOT NULL,
	term INTEGER NOT NULL)`); err != nil {
		return err
	}
	var stamp string
	err = db.QueryRow(`SELECT v FROM meta WHERE k='stamp'`).Scan(&stamp)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM rows`).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return errors.New("metacopy: rows with no stamp")
		}
		if _, err := db.Exec(`INSERT INTO meta VALUES ('stamp', ?), ('term', '1')`, c.stamp); err != nil {
			return err
		}
		c.prevTerm, c.term = 0, 1
		return nil
	case err != nil:
		return err
	case stamp != c.stamp:
		return fmt.Errorf("metacopy: %s has another stamp", c.path)
	}
	var term int64
	if err := db.QueryRow(`SELECT CAST(v AS INTEGER) FROM meta WHERE k='term'`).Scan(&term); err != nil {
		return err
	}
	if _, err := db.Exec(`UPDATE meta SET v=? WHERE k='term'`, fmt.Sprint(term+1)); err != nil {
		return err
	}
	c.prevTerm, c.term = term, term+1
	return nil
}

// Path is the copy's file.
func (c *Copy) Path() string { return c.path }

// Close ends one open; the last closes the file and lets the lock go.
func (c *Copy) Close() error {
	openMu.Lock()
	defer openMu.Unlock()
	c.refs--
	if c.refs > 0 {
		return nil
	}
	delete(opened, c.path)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeDB()
	unlock(c.lock)
	return nil
}

// Remove closes the copy and deletes its file: the program's call after
// it removed the filesystem from the store (MC-7).
func (c *Copy) Remove() error {
	openMu.Lock()
	c.refs = 1
	openMu.Unlock()
	path := c.path
	c.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm", path + ".aside", path + ".lock"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Off reports whether the copy has turned itself off (MC-8).
func (c *Copy) Off() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.off
}

// Failures is how many rows could not be kept (MC-9).
func (c *Copy) Failures() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failures
}

func (c *Copy) tell(what, msg string) {
	if c.told[what] {
		return
	}
	c.told[what] = true
	if c.opts.Notify != nil {
		c.opts.Notify(msg)
	}
}

// ErrDiskFull is a full disk under the copy's database (MC-9, the owner's
// rule of 2026-12-11). The program stops there (stop), so no caller sees
// this in a running program and none needs to handle it. Where stop is
// replaced (tests), it is the answer of the operation that met the full
// disk and of every one after it, with no request to the store.
var ErrDiskFull = errors.New("metacopy: the local copy's disk is full: every operation is refused until space is freed and the program is started again")

// stop ends the program. A full disk stops everything (the owner's rule of
// 2026-12-11: "If the disk is full, everything stops. That is at start,
// during run, at the end… you crash, whatever"). Nothing is saved and no
// clean shutdown is recorded, so the next start trusts nothing the copy
// holds (MC-4). Tests replace it, and then every operation is ErrDiskFull.
var stop = func(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}

func fullMsg(path string, err error) string {
	return "icbfs: the disk that holds the local copy " + path + " is full: stopping the program. Free space and start it again: " + err.Error()
}

// stopIfFull stops the program when err is a full disk.
func stopIfFull(path string, err error) bool {
	if !isDiskFull(err) {
		return false
	}
	stop(fullMsg(path, err))
	return true
}

// refuse is the one thing a full disk does: the program is told and stops
// (MC-9). Called with mu held.
func (c *Copy) refuse(err error) {
	if c.full {
		return
	}
	c.full = true
	c.failures++
	c.tell("full", fullMsg(c.path, err))
	stop(fullMsg(c.path, err))
}

// DiskFull reports whether the copy refuses every operation (ErrDiskFull).
// An open that refused is never a clean one: its opener must not record it
// as one, and the next open confirms nothing it holds.
func (c *Copy) DiskFull() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.full
}

// errOr is ErrDiskFull when the copy refuses, err otherwise. Called with
// mu held.
func (c *Copy) errOr(err error) error {
	if c.full {
		return ErrDiskFull
	}
	return err
}

// fail is the one place that decides what a failed write of the copy
// means: a full disk refuses everything (MC-9), anything else turns the
// copy off for this open (MC-8). Called with mu held.
func (c *Copy) fail(err error) {
	if isDiskFull(err) {
		c.refuse(err)
		return
	}
	if c.off {
		return
	}
	c.off = true
	c.tell("off", "the local copy "+c.path+" turned itself off: "+err.Error())
}

// failLowering is fail for a mark that could not be lowered: such a row
// must not stay Confirmed, so a full disk refuses everything (MC-9) and
// anything else turns the copy off, with which no row is held (MC-8).
// Called with mu held.
func (c *Copy) failLowering(err error) {
	if isDiskFull(err) {
		c.refuse(err)
		return
	}
	if c.off {
		return
	}
	c.off = true
	c.tell("off", "the local copy "+c.path+" turned itself off, a mark could not be lowered: "+err.Error())
}

func isDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, errDiskFull) || sqliteFull(err)
}

var errDiskFull = errors.New("disk full")

// lowerRow lowers key's row's mark. Called with mu held.
func (c *Copy) lowerRow(key string) error {
	if c.failLower != nil {
		if err := c.failLower(key); err != nil {
			return err
		}
	}
	_, err := c.db.Exec(`UPDATE rows SET term=0 WHERE key=?`, key)
	return err
}

// get reads key's row. ok is false when it isn't held, or the copy is
// off or refuses. Called with mu held.
func (c *Copy) get(key string) (Row, bool) {
	if c.off || c.full || c.db == nil {
		return Row{}, false
	}
	var r Row
	var gone, hasBody int
	var mtime, term int64
	var md string
	err := c.db.QueryRow(`SELECT gone, version, etag, size, mtime, md, body, hasbody, term FROM rows WHERE key=?`, key).
		Scan(&gone, &r.VersionID, &r.ETag, &r.Size, &mtime, &md, &r.Body, &hasBody, &term)
	if errors.Is(err, sql.ErrNoRows) {
		return Row{}, false
	}
	if err != nil {
		c.fail(err)
		return Row{}, false
	}
	if _, statErr := os.Stat(c.path); statErr != nil {
		c.fail(statErr)
		return Row{}, false
	}
	r.Key, r.Gone, r.HasBody = key, gone != 0, hasBody != 0
	r.Metadata = decodeMD(md)
	if mtime != 0 {
		r.LastModified = time.Unix(0, mtime).UTC()
	}
	r.Confirmed = term == c.term && c.inFlight[key] == 0
	return r, true
}

// Get is key's row as held, and whether it is held.
func (c *Copy) Get(key string) (Row, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.get(key)
}

// put keeps r, Confirmed when confirmed and no write of it is under way
// (MC-21, MC-32), Not confirmed otherwise. Called with mu held.
func (c *Copy) put(r Row, confirmed bool) {
	if c.off || c.db == nil {
		return
	}
	term := c.term
	if !confirmed || c.inFlight[r.Key] != 0 {
		term = 0
	}
	if !r.HasBody {
		r.Body = nil
	}
	var mtime int64
	if !r.LastModified.IsZero() {
		mtime = r.LastModified.UnixNano()
	}
	var err error
	if c.failRow != nil {
		err = c.failRow(r.Key)
	}
	if err == nil {
		_, err = c.db.Exec(`INSERT OR REPLACE INTO rows VALUES (?,?,?,?,?,?,?,?,?,?)`,
			r.Key, b2i(r.Gone), r.VersionID, r.ETag, r.Size, mtime, encodeMD(r.Metadata), r.Body, b2i(r.HasBody), term)
	}
	if err != nil {
		c.fail(err) // a full disk refuses, a newly kept row included (MC-9)
	}
}

// MarkNotConfirmed leaves key's row, if any, Not confirmed and moves its
// sequence number, so a read under way can't confirm it (MC-32). For the
// inputs (1c, MC-26 to MC-30) and a refused write (MC-22).
func (c *Copy) MarkNotConfirmed(keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.markNotConfirmed(keys...)
}

func (c *Copy) markNotConfirmed(keys ...string) {
	for _, k := range keys {
		c.bump(k)
		if c.off || c.db == nil {
			continue
		}
		if err := c.lowerRow(k); err != nil {
			c.failLowering(err)
		}
	}
}

// MoveTerm moves the file's term: no row is Confirmed after it, in one
// write ("forget everything", MC-30; for 1c).
func (c *Copy) MoveTerm() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seqAll++ // moves every key's number, held or not
	if c.full {
		return ErrDiskFull
	}
	if c.off || c.db == nil {
		return nil
	}
	var err error
	if c.failLower != nil {
		err = c.failLower("")
	}
	if err == nil {
		_, err = c.db.Exec(`UPDATE meta SET v=? WHERE k='term'`, fmt.Sprint(c.term+1))
	}
	if err != nil {
		c.failLowering(err)
		return c.errOr(err)
	}
	c.term++
	return nil
}

// Seq is key's sequence number now: a reader takes it before the store's
// request and hands it to the row's write (MC-32; for 1c and bulk).
func (c *Copy) Seq(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seqOf(key)
}

func (c *Copy) seqOf(key string) uint64 { return c.seq[key] + c.seqAll<<32 }

// held says something is under way that may compare key's sequence number
// with the one it took: a write, a read, or a bulk pass (MC-40).
func (c *Copy) held(key string) bool {
	return c.inFlight[key] > 0 || c.reading[key] > 0 || c.bulk > 0
}

// bump moves key's sequence number, if anything under way could compare it
// (a number nobody holds is not kept: MC-40). Called with mu held.
func (c *Copy) bump(key string) {
	if c.held(key) {
		c.seq[key]++
	}
}

// settle drops key's sequence number once nothing under way holds it (MC-40).
// Called with mu held.
func (c *Copy) settle(key string) {
	if !c.held(key) {
		delete(c.seq, key)
	}
}

// Terms are the file's term now and the one the last run left ("trust
// what you hold", MC-31, is 1c's: rows at the previous term become
// Confirmed).
func (c *Copy) Terms() (now, previous int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.term, c.prevTerm
}

// Erase deletes the rows of keys, or of every key under prefix (MC-25).
func (c *Copy) erase(key string, prefix bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if prefix {
		c.seqAll++ // moves every key's number, held or not
	} else {
		c.bump(key)
	}
	if c.off || c.db == nil {
		return
	}
	var err error
	if c.failErase != nil {
		err = c.failErase(key)
	}
	switch {
	case err != nil:
	case prefix:
		_, err = c.db.Exec(`DELETE FROM rows WHERE substr(key, 1, ?) = ?`, len(key), key)
	default:
		_, err = c.db.Exec(`DELETE FROM rows WHERE key=?`, key)
	}
	if err != nil {
		c.fail(err) // a full disk refuses: the erased row is never answered from (MC-9)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetWrongMarkHook sets fn to be told of each key the copy held as
// Confirmed that had changed (MC-38; T106-1d's count and the program's
// hook). It may be nil.
func (c *Copy) SetWrongMarkHook(fn func(key string)) {
	c.mu.Lock()
	c.onWrongMark = fn
	c.mu.Unlock()
}

func (c *Copy) wrongMark(key string) {
	c.mu.Lock()
	fn := c.onWrongMark
	c.mu.Unlock()
	if fn != nil {
		fn(key)
	}
}
