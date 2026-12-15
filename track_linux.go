//go:build linux

package main

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// watchMask is what marks a path dirty: every event that moves a path's
// change time or adds or removes a name. IN_ONLYDIR because only directories
// are watched; their events name the child that changed.
const watchMask = syscall.IN_MODIFY | syscall.IN_ATTRIB | syscall.IN_CLOSE_WRITE |
	syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO |
	syscall.IN_DONT_FOLLOW | syscall.IN_ONLYDIR

// tracker records the paths written since start through inotify, so a
// capture need only stat those instead of every path of the image. Every
// directory under the root is watched as start lists it, before the restore
// and before anything in the sandbox runs; a directory made later is watched
// when its creation is seen, and scanned, since what was made in it before
// the watch raised no event.
//
// A capture may trust the tracker only while no event was lost: a queue
// overflow or a watch that could not be added sends captures back to the full
// walk, and the next full walk, once no event is lost during it, seeds it again.
type tracker struct {
	file *os.File // the inotify descriptor, on the runtime's poller so close ends run
	fd   int      // the same descriptor, for adding watches (File.Fd would make it blocking)
	root string
	skip func(rel string) bool

	mu    sync.Mutex
	dirs  map[int32]string    // watch descriptor → root-relative directory ("." is the root)
	dirty map[string]struct{} // root-relative paths written, created or removed
	// broken is a directory that could not be watched: its writes would never
	// show, so no capture trusts the tracker again.
	broken bool
	// lost counts overflowed queues; seed is its value when the tracker was
	// last known complete, and seeded whether it ever was.
	lost   int
	seed   int
	seeded bool
	// paths a full walk found changed or deleted, which the next captures
	// stat again: they differ from the image without raising new events.
	carried map[string]struct{}

	// Sync markers: events are read in the background, so a plan first
	// writes a marker at the root and waits for its event, which the kernel
	// queues after every earlier one.
	waiting map[string]chan struct{}
}

// syncTimeout bounds the wait for a marker's event; past it the tracker
// counts events as lost, and the plan walks.
const syncTimeout = 5 * time.Second

func newTracker(root string, skip func(rel string) bool) (*tracker, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	return &tracker{
		file:    os.NewFile(uintptr(fd), "inotify"),
		fd:      fd,
		root:    root,
		skip:    skip,
		dirs:    map[int32]string{},
		dirty:   map[string]struct{}{},
		carried: map[string]struct{}{},
		waiting: map[string]chan struct{}{},
	}, nil
}

// watch adds a watch on a root-relative directory. Adding one to a directory
// already watched returns its descriptor, so a directory renamed and scanned
// again maps to its new name.
func (t *tracker) watch(rel string) {
	wd, err := syscall.InotifyAddWatch(t.fd, filepath.Join(t.root, filepath.FromSlash(rel)), watchMask)
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		// A directory gone since it was listed raised its own deletion.
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ENOTDIR) {
			t.broken = true
		}
		return
	}
	t.dirs[int32(wd)] = rel
}

// started marks the tracker complete: every directory start listed is watched.
func (t *tracker) started() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seed, t.seeded = t.lost, true
}

// run reads events until the descriptor is closed.
func (t *tracker) run() {
	buf := make([]byte, 64<<10)
	for {
		n, err := t.file.Read(buf)
		if err != nil || n <= 0 {
			return
		}
		var made []string
		var done []chan struct{}
		for off := 0; off+syscall.SizeofInotifyEvent <= n; {
			ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
			name := ""
			if ev.Len > 0 {
				raw := buf[off+syscall.SizeofInotifyEvent : off+syscall.SizeofInotifyEvent+int(ev.Len)]
				name = strings.TrimRight(string(raw), "\x00")
			}
			off += syscall.SizeofInotifyEvent + int(ev.Len)
			dir, marker := t.event(ev.Wd, ev.Mask, name)
			if dir != "" {
				made = append(made, dir)
			}
			if marker != nil {
				done = append(done, marker)
			}
		}
		// A sync marker is released only after the directories created or
		// moved in earlier in its batch are scanned, so take() sees them.
		for _, dir := range made {
			t.scan(dir)
		}
		for _, marker := range done {
			close(marker)
		}
	}
}

// event records one event and returns a directory created or moved in, which
// the caller watches and scans, and the waiter of a sync marker, which the
// caller releases once those scans are done.
func (t *tracker) event(wd int32, mask uint32, name string) (string, chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if mask&syscall.IN_Q_OVERFLOW != 0 {
		t.lost++
		return "", nil
	}
	dir, ok := t.dirs[wd]
	if !ok {
		return "", nil
	}
	if dir == "." && isMarker(name) {
		done, ok := t.waiting[name]
		if ok {
			delete(t.waiting, name)
		}
		return "", done
	}
	if mask&syscall.IN_IGNORED != 0 {
		delete(t.dirs, wd)
		return "", nil
	}
	if name == "" {
		return "", nil
	}
	rel := name
	if dir != "." {
		rel = dir + "/" + name
	}
	if mask&(syscall.IN_CREATE|syscall.IN_DELETE|syscall.IN_MOVED_FROM|syscall.IN_MOVED_TO) != 0 && dir != "." {
		// Adding or removing a name moves the directory's own times, even
		// when the name itself is never captured.
		t.dirty[dir] = struct{}{}
	}
	if t.skip(rel) {
		return "", nil
	}
	t.dirty[rel] = struct{}{}
	if mask&syscall.IN_ISDIR != 0 && mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 {
		return rel, nil
	}
	return "", nil
}

// scan watches a directory made or moved in, and everything under it, and
// marks all of it dirty: what was written there before its watch raised
// nothing.
func (t *tracker) scan(rel string) {
	err := filepath.WalkDir(filepath.Join(t.root, filepath.FromSlash(rel)), func(abs string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			// Gone again: the event that removed it is on its way.
			return nil
		}
		if err != nil {
			return err
		}
		sub, err := filepath.Rel(t.root, abs)
		if err != nil {
			return err
		}
		sub = filepath.ToSlash(sub)
		if t.skip(sub) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			t.watch(sub)
		}
		t.mu.Lock()
		t.dirty[sub] = struct{}{}
		t.mu.Unlock()
		return nil
	})
	if err != nil {
		// Part of the subtree went unwatched: only a walk sees it now.
		t.mu.Lock()
		t.broken = true
		t.mu.Unlock()
	}
}

// usable reports whether every write since start, or since the last seed,
// is in the tracker.
func (t *tracker) usable() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seeded && !t.broken && t.lost == t.seed
}

// unusable says why usable is false: "untracked" without a tracker, "unseeded"
// before start, "broken" once a directory went unwatched, and "lost" once an
// event was dropped. It is empty while the tracker is usable.
func (t *tracker) unusable() string {
	if t == nil {
		return "untracked"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case !t.seeded:
		return "unseeded"
	case t.broken:
		return "broken"
	case t.lost != t.seed:
		return "lost"
	}
	return ""
}

// sync returns once every event raised before it was called is recorded.
func (t *tracker) sync() {
	if t == nil {
		return
	}
	name := newMarker()
	done := make(chan struct{})
	t.mu.Lock()
	t.waiting[name] = done
	t.mu.Unlock()
	abs := filepath.Join(t.root, name)
	// O_EXCL: a name that somehow exists is never truncated or removed.
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_ = f.Close()
		_ = os.Remove(abs)
		select {
		case <-done:
			return
		case <-time.After(syncTimeout):
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.waiting, name)
	t.lost++
}

// take moves the dirty paths aside for a plan and notes the lost count, so
// reseed can tell whether a walk that follows saw everything.
func (t *tracker) take() (map[string]struct{}, int) {
	if t == nil {
		return nil, 0
	}
	t.sync()
	t.mu.Lock()
	defer t.mu.Unlock()
	aside := t.dirty
	t.dirty = map[string]struct{}{}
	return aside, t.lost
}

// giveBack returns paths a plan took that are still needed.
func (t *tracker) giveBack(aside map[string]struct{}) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for rel := range aside {
		t.dirty[rel] = struct{}{}
	}
}

// carriedPaths returns what the last full walk found changed or deleted.
func (t *tracker) carriedPaths() map[string]struct{} {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.carried)
}

// reseed takes a full walk's result, begun after take returned lost: when no
// event was lost since, what it found is carried in place of what was taken,
// and the tracker is complete again. It reports whether it took the result.
func (t *tracker) reseed(lost int, found *plan) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lost != lost {
		return false
	}
	t.carried = make(map[string]struct{}, len(found.changed)+len(found.deleted))
	for _, rel := range found.changed {
		t.carried[rel] = struct{}{}
	}
	for _, rel := range found.deleted {
		t.carried[rel] = struct{}{}
	}
	t.seed, t.seeded = lost, true
	return true
}

// rebase drops what the tracker carries once a new base holds it.
func (t *tracker) rebase() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.carried = map[string]struct{}{}
}

// close stops the tracker.
func (t *tracker) close() {
	if t != nil {
		_ = t.file.Close()
	}
}
