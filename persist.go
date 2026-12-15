package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Persistence keeps a sandbox's filesystem across stop and resume. When the
// sandbox is started with SANDBOX_PERSIST_ENDPOINT, the server:
//
//  1. lists the image's paths before anything runs, and notes the time;
//  2. restores the sandbox's last capture over it, before it serves;
//  3. captures what changed since that time on POST /persist, and every
//     interval in the background, as one zstd-compressed tar uploaded over the
//     previous one.
//
// Where the sidecar serves a second object (the delta), a capture after the
// first uploads only what changed since the full capture in storage (the
// base), over the previous delta. A delta names the base it builds on, so a
// delta left over a newer base is never applied. When the delta would be half
// the base or more, the capture uploads a new base instead.
//
// A path changed when its change time is at or after the start: writing,
// truncating, chmod, chown, utimes and a rename over all advance it, and no
// program can set it back. Paths the image had and the sandbox lacks are
// deletions. So start needs only the image's path names, a directory listing
// per directory, and not a stat of every file.
//
// On Linux the start listing also watches every directory with inotify (see
// track_linux.go), so a capture judges only the paths written since the last
// one, plus the mounts, which inotify on the root does not see, instead of
// lstat-ing every path. It judges them by the same rules and digest as the
// walk. A lost event, a directory that could not be watched, or a full walk
// older than fullWalkEvery makes the capture walk instead, and a walk seeds
// the tracker again.
//
// A capture is the whole writable filesystem relative to the image: new and
// changed files, directories and symlinks, plus a list of the image's paths
// that were deleted. It is made from inside the sandbox because under gVisor
// the root filesystem's writes live in the sandbox's own overlay, where nothing
// outside can read them as files.
//
// The server never holds storage credentials. It asks the endpoint (the
// workload sidecar, on the pod's loopback) for a pre-signed URL for the one
// object the sandbox persists to, and uses it.

// deletedName is the archive entry listing deleted image paths, one per line.
// It is the last entry, and a path of that name in the sandbox is not captured.
const deletedName = ".sandbox-persist-deleted"

// baseName is a delta's first entry: the ETag of the base it applies to.
const baseName = ".sandbox-persist-base"

// deltaObject is the sidecar's name for the delta object.
const deltaObject = "delta"

// errNoDelta is a sidecar that serves no delta object: an orchestrator from
// before deltas. Every capture is then a full one.
var errNoDelta = errors.New("the sidecar serves no delta object")

// errStaleDelta is a delta made over a base other than the one restored.
var errStaleDelta = errors.New("delta builds on another base")

// tempPattern names the capture's temporary file, which is never captured.
const tempPattern = ".sandbox-persist-*.tar.zst"

// errTooLarge fails a capture whose archive passes the size cap.
var errTooLarge = errors.New("capture exceeds the persist size limit")

// defaultSkip returns the paths never captured or restored, relative to the
// root: kernel filesystems, the files the container runtime writes into every
// container, and caches that are cheaper to rebuild than to store.
func defaultSkip() []string {
	return []string{
		"proc", "sys", "dev", "run", "var/run",
		"etc/hosts", "etc/hostname", "etc/resolv.conf", "etc/mtab",
		"var/cache", "var/lib/apt/lists",
	}
}

// fileState is what a capture compares to tell a changed path from the image's.
type fileState struct {
	mode       fs.FileMode
	size       int64
	mtime      int64
	ctime      int64
	uid, gid   uint32
	linkTarget string
}

// Saved is what a capture left in storage.
type Saved struct {
	ETag string `json:"etag"`
	Size int64  `json:"size"`
}

type persister struct {
	endpoint string // the sidecar's persist base URL
	root     string // the filesystem captured; "/" outside tests
	skip     []string
	maxBytes int64 // 0 = no cap
	tmpDir   string
	self     string // this binary, never overwritten by a restore
	// moved is where a capture's names under the workspace now restore to,
	// both root-relative, when the workspace is a link into its volume: an
	// archive saved while the workspace was the volume itself still lands in
	// it. Empty when the workspace is not linked.
	moved  struct{ from, to string }
	client *http.Client
	log    *slog.Logger

	image map[string]bool // the image's paths, root-relative, as start found them
	since int64           // change time, in nanoseconds, from which a path counts as changed

	// track records what the sandbox writes, so a capture stats those paths
	// instead of walking the image; nil where inotify is unavailable.
	track *tracker
	// volatile are the mounts a tracked capture still walks: volumes other
	// containers of the pod can write to, unseen by inotify in here.
	volatile []string
	walkedAt time.Time           // the last full walk, or start
	walked   string              // why the last plan walked, empty when it was tracked
	listed   time.Duration       // how long the image listing took
	aside    map[string]struct{} // what the current plan took from track

	mu         sync.Mutex // one capture at a time
	lastDigest uint64
	lastSaved  *Saved

	deltas bool  // the sidecar serves a delta object
	base   *base // the full capture deltas build on; nil until one is known
	// staleDelta is a delta in storage over no base this session knows: one
	// the restore left out, or one over a base a full capture replaced.
	staleDelta bool

	// What the last restore left, until the first capture compares against
	// it: the paths it wrote, the state of those and of the directories above
	// them (writing into a directory moves its times), the deletions it
	// applied, and the capture it came from. A first capture that finds
	// exactly that uploads nothing, without a second walk at start to learn it.
	restored        map[string]fileState
	restoredPaths   []string
	restoredDeleted []string
	restoredSaved   *Saved
}

// base is the full capture in storage, as this session knows it.
type base struct {
	saved Saved
	// since is the change time from which a path counts as changed since
	// this base: read before its capture walked, or after its restore.
	since   int64
	paths   map[string]bool // the paths it holds
	deleted map[string]bool // the topmost image paths it deletes
	// delta is the delta in storage over this base, nil when there is none,
	// and deltaDigest the plan it was made from.
	delta       *Saved
	deltaDigest uint64
}

// total is what storage holds: the base and its delta.
func (b *base) total() *Saved {
	if b.delta == nil {
		return &b.saved
	}
	return &Saved{ETag: b.delta.ETag, Size: b.saved.Size + b.delta.Size}
}

// gone reports whether rel is an image path this base deletes, itself or
// under a directory it deletes.
func (b *base) gone(rel string) bool {
	for ; rel != "."; rel = path.Dir(rel) {
		if b.deleted[rel] {
			return true
		}
	}
	return false
}

func set(paths []string) map[string]bool {
	m := make(map[string]bool, len(paths))
	for _, rel := range paths {
		m[rel] = true
	}
	return m
}

// newPersister reads its configuration from the environment. It returns nil
// for a sandbox that is not persistent.
func newPersister(log *slog.Logger) (*persister, error) {
	return idlePersister(log).configure()
}

// idlePersister is a persister the environment has not configured yet: it
// can list the image, while a warm pod waits for its claim, but it has
// nowhere to save to.
func idlePersister(log *slog.Logger) *persister {
	self, _ := os.Executable()
	return &persister{
		root:   "/",
		skip:   defaultSkip(),
		tmpDir: os.TempDir(),
		self:   self,
		client: &http.Client{},
		log:    log,
	}
}

// configure reads where and what to save from the environment, which a warm
// pod learns only from its claim. It returns nil for a sandbox that is not
// persistent.
func (p *persister) configure() (*persister, error) {
	endpoint := os.Getenv("SANDBOX_PERSIST_ENDPOINT")
	if endpoint == "" {
		return nil, nil
	}
	maxBytes, err := envInt("SANDBOX_PERSIST_MAX_BYTES", 0)
	if err != nil {
		return nil, err
	}
	skip := defaultSkip()
	for p := range strings.SplitSeq(os.Getenv("SANDBOX_PERSIST_EXCLUDE"), ",") {
		if p = strings.Trim(strings.TrimSpace(p), "/"); p != "" {
			skip = append(skip, p)
		}
	}
	p.endpoint = strings.TrimSuffix(endpoint, "/")
	p.maxBytes = maxBytes
	p.skip = skip
	p.tmpDir = os.TempDir()
	if target := os.Getenv(envWorkspaceTarget); target != "" {
		p.moved.from = strings.Trim(filepath.Clean(env(envWorkspace, defaultWorkspace)), "/")
		p.moved.to = strings.Trim(filepath.Clean(target), "/")
		// An exclusion named through the workspace means the files the
		// capture finds under the target.
		for _, s := range skip {
			if moved, ok := p.relocate(s, false); ok && moved != s {
				p.skip = append(p.skip, moved)
			}
		}
	}
	return p, nil
}

// relocate maps a capture's name under the linked workspace onto the link's
// target. The link is the agent's to make, never restored: a symlink entry
// for it is dropped (ok false), and a directory entry for it names the target.
func (p *persister) relocate(rel string, symlink bool) (string, bool) {
	from := p.moved.from
	switch {
	case from == "":
		return rel, true
	case rel == from:
		return p.moved.to, !symlink
	case strings.HasPrefix(rel, from+"/"):
		return p.moved.to + rel[len(from):], true
	}
	return rel, true
}

// prepare lists the image, before anything in the sandbox runs. A warm pod
// does it while it waits for a claim, which then does not wait for it.
//
// The tracker is not started here: its events wait in the inotify queue, and
// start runs it once the claim's exclusions are known.
func (p *persister) prepare() error {
	began := time.Now()
	since, err := p.clock()
	if err != nil {
		return fmt.Errorf("read filesystem clock: %w", err)
	}
	p.since = since
	if track, err := newTracker(p.root, p.untracked); err == nil {
		p.track = track
	} else {
		p.log.Info("persist: changes not tracked, every capture walks", "error", err)
	}
	image, err := p.list()
	if err != nil {
		p.track.close()
		p.track = nil
		return fmt.Errorf("list image: %w", err)
	}
	p.image = image
	p.track.started()
	p.walkedAt = time.Now()
	p.listed = time.Since(began)
	return nil
}

// start restores the last capture, after listing the image unless prepare
// already did. It must finish before the sandbox serves: a sandbox that
// serves an empty filesystem after a failed restore would overwrite its only
// capture with nothing on its next save, so a failed restore fails the start.
func (p *persister) start(ctx context.Context) error {
	ahead := p.image != nil
	if !ahead {
		if err := p.prepare(); err != nil {
			return err
		}
	}
	// A listing made ahead of the claim used the default exclusions; what the
	// claim excludes was never the image's.
	maps.DeleteFunc(p.image, func(rel string, _ bool) bool { return p.untracked(rel) })
	if p.track != nil {
		go p.track.run()
	}
	if ahead {
		// The bound on trusting the tracker runs from the claim, not from the
		// listing: a warm pod runs nothing that writes while it waits, and it
		// can wait for longer than the bound, which made every capture of a
		// claimed pod walk.
		p.walkedAt = time.Now()
	}
	// Read now, not when listed: a claim mounts its artifacts before it starts
	// the agent.
	p.volatile = p.mounts()
	p.log.Info("persist image listed", "paths", len(p.image), "tracked", p.track.usable(),
		"volatile", p.volatile, "ahead", ahead, "millis", p.listed.Milliseconds())

	began := time.Now()
	deltaURL, err := p.presign(ctx, http.MethodGet, deltaObject)
	switch {
	case errors.Is(err, errNoDelta):
	case err != nil:
		return fmt.Errorf("restore: %w", err)
	default:
		p.deltas = true
	}
	saved, done, err := p.restore(ctx, "", "")
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	if saved == nil {
		p.log.Info("persist: nothing to restore, first run", "deltas", p.deltas)
		return nil
	}
	extracted := time.Since(began)
	if !p.deltas {
		p.remember(saved, done)
		p.log.Info("persist restored", "size", saved.Size, "paths", len(done.paths),
			"millis", time.Since(began).Milliseconds(), "extractMillis", extracted.Milliseconds())
		return nil
	}

	// Read after the base is down and before its delta goes on: what the
	// delta writes then counts as changed since the base, as it was.
	since, err := p.nextTick()
	if err != nil {
		return fmt.Errorf("read filesystem clock: %w", err)
	}
	p.base = &base{saved: *saved, since: since, paths: set(done.paths), deleted: set(done.deleted)}
	delta, deltaDone, err := p.restore(ctx, deltaURL, saved.ETag)
	switch {
	case errors.Is(err, errStaleDelta):
		delta, deltaDone = nil, &applied{}
		p.staleDelta = true
		p.log.Info("persist: delta builds on another base, left out")
	case err != nil:
		return fmt.Errorf("restore delta: %w", err)
	case delta == nil:
		deltaDone = &applied{}
	}
	p.remember(delta, deltaDone)
	deltaSize := int64(0)
	if delta != nil {
		deltaSize = delta.Size
	}
	p.log.Info("persist restored", "size", saved.Size, "paths", len(done.paths),
		"deltaSize", deltaSize, "deltaPaths", len(deltaDone.paths),
		"millis", time.Since(began).Milliseconds(), "extractMillis", extracted.Milliseconds())
	return nil
}

// remember records what a restore left, so the next capture uploads only once
// something changes: saved is what storage holds for the paths done wrote,
// nil when nothing was restored. Only the restored paths are stated here; the
// capture's own walk finds anything else.
func (p *persister) remember(saved *Saved, done *applied) {
	p.restored = make(map[string]fileState, len(done.paths))
	for _, rel := range done.paths {
		for ; rel != "."; rel = path.Dir(rel) {
			if _, seen := p.restored[rel]; seen {
				break
			}
			if info, err := os.Lstat(filepath.Join(p.root, rel)); err == nil {
				p.restored[rel] = p.stat(rel, info)
			}
		}
	}
	p.restoredPaths, p.restoredDeleted, p.restoredSaved = done.paths, done.deleted, saved
}

// clock returns the change time from which a path counts as changed. Nothing
// in the sandbox has run yet, so everything with an earlier change time is as
// the image left it. It is read from the filesystem, by stamping a file,
// rather than from the system clock: a kernel stamps files from a coarse
// clock that can trail the system clock by a tick, and a restore written in
// that tick would otherwise read as the image's and never be captured again.
// A path stamped in the same tick as the probe counts as changed: that costs a
// few bytes, never a lost change.
func (p *persister) clock() (int64, error) {
	probe, err := os.CreateTemp(p.tmpDir, tempPattern)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
	}()
	info, err := probe.Stat()
	if err != nil {
		return 0, err
	}
	return statOf(info).ctime, nil
}

// nextTick returns the first filesystem time after the current one: every
// path written before the call has an earlier change time. A path stamped in
// the same tick as clock's probe would otherwise count as changed.
func (p *persister) nextTick() (int64, error) {
	now, err := p.clock()
	if err != nil {
		return 0, err
	}
	for range 1000 {
		time.Sleep(time.Millisecond)
		next, err := p.clock()
		if err != nil || next > now {
			return next, err
		}
	}
	return now, nil
}

// unchangedSinceRestore reports whether a plan finds the filesystem exactly
// as the last restore left it: every changed path one the restore wrote or
// wrote under, in the state it left it; every path it wrote still there; and
// the same deletions. Anything written, created or removed since moves a
// ctime (the parent directory's, for a create or a removal) or drops a path,
// so it never matches.
func (p *persister) unchangedSinceRestore(plan *plan) bool {
	if !slices.Equal(plan.deleted, p.restoredDeleted) {
		return false
	}
	changed := make(map[string]bool, len(plan.changed))
	for i, rel := range plan.changed {
		if state, ok := p.restored[rel]; !ok || state != plan.states[i] {
			return false
		}
		changed[rel] = true
	}
	for _, rel := range p.restoredPaths {
		if !changed[rel] {
			return false
		}
	}
	return true
}

// loop captures every interval until ctx ends.
func (p *persister) loop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			capture, cancel := context.WithTimeout(ctx, 15*time.Minute)
			if _, err := p.capture(capture); err != nil {
				p.log.Warn("persist: background capture failed", "error", err)
			}
			cancel()
		}
	}
}

// handlePersist serves POST /persist: a confirmed capture.
func (s *server) handlePersist(w http.ResponseWriter, r *http.Request) {
	saved, err := s.persist.capture(r.Context())
	switch {
	case errors.Is(err, errTooLarge):
		writeError(w, http.StatusInsufficientStorage, err.Error())
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusOK, saved)
	}
}

// skipped reports whether a root-relative path is never captured.
func (p *persister) skipped(rel string) bool {
	if rel == deletedName || rel == baseName {
		return true
	}
	for _, s := range p.skip {
		if rel == s || strings.HasPrefix(rel, s+"/") {
			return true
		}
	}
	return false
}

// walk visits every capturable path under the root, relative to it, with its
// lstat. Unreadable directories are skipped: the sandbox could not have
// changed what it cannot read.
func (p *persister) walk(visit func(rel string, info fs.FileInfo) error) error {
	return p.entries(".", func(rel string, d fs.DirEntry) error {
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // gone since it was listed
		}
		if err != nil {
			return err
		}
		if !keptType(info.Mode()) {
			return nil
		}
		return visit(rel, info)
	})
}

// keptType reports whether a path of this type is a file to keep: fifos,
// sockets and devices are not.
func keptType(mode fs.FileMode) bool {
	return mode.IsRegular() || mode.IsDir() || mode&fs.ModeSymlink != 0
}

// list returns the capturable paths under the root by name alone: one
// directory read per directory, and no stat per file.
//
// With a tracker, it watches every directory it lists: start lists before the
// restore and before anything in the sandbox runs, so from then on every write
// is seen.
func (p *persister) list() (map[string]bool, error) {
	paths := map[string]bool{}
	if p.track != nil {
		p.track.watch(".")
	}
	err := p.entries(".", func(rel string, d fs.DirEntry) error {
		if keptType(d.Type()) {
			paths[rel] = true
			if p.track != nil && d.IsDir() {
				p.track.watch(rel)
			}
		}
		return nil
	})
	return paths, err
}

// entries visits every capturable path under the root-relative directory
// from, relative to the root, as its directory listed it.
func (p *persister) entries(from string, visit func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(filepath.Join(p.root, filepath.FromSlash(from)), func(abs string, d fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(p.root, abs)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if err != nil {
			if rel == "." {
				return err
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if rel == "." {
			return nil
		}
		if p.untracked(rel) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		return visit(rel, d)
	})
}

// untracked reports whether a root-relative path is never captured: a
// skipped path, this binary, or a capture's own temporary file.
func (p *persister) untracked(rel string) bool {
	if p.skipped(rel) || isMarker(rel) {
		return true
	}
	abs := filepath.Join(p.root, filepath.FromSlash(rel))
	if abs == p.self {
		return true
	}
	if filepath.Dir(abs) == filepath.Clean(p.tmpDir) {
		if ok, _ := filepath.Match(tempPattern, path.Base(rel)); ok {
			return true
		}
	}
	return false
}

func (p *persister) stat(rel string, info fs.FileInfo) fileState {
	e := statOf(info)
	if info.Mode()&fs.ModeSymlink != 0 {
		e.linkTarget, _ = os.Readlink(filepath.Join(p.root, rel))
	}
	return e
}

// plan is what one capture writes.
type plan struct {
	changed []string    // root-relative, in walk order (parents first)
	states  []fileState // the state of each changed path, as planned
	deleted []string    // topmost deleted image paths, sorted
	digest  uint64      // identifies the plan, to skip an upload of nothing new
}

// plan finds what differs: from the image when b is nil, for a full capture;
// otherwise from base b, for a delta. A path is changed when its change time
// is at or after the threshold, or when neither the image nor the base has
// it. A deletion is a path the image or the base has and the walk did not
// find, listed only where its parent is still there.
// syncPrefix names the tracker's sync markers, made and removed at the root.
// A marker is the prefix and 32 random hex digits, so no path a program
// writes is mistaken for one.
const syncPrefix = ".sandbox-persist-sync-"

// newMarker names a new sync marker.
func newMarker() string {
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails on Linux
	return syncPrefix + hex.EncodeToString(id)
}

// isMarker reports whether rel is a sync marker at the root.
func isMarker(rel string) bool {
	id, ok := strings.CutPrefix(rel, syncPrefix)
	if !ok || len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// inode identifies a file across the filesystems under the root.
type inode struct{ dev, ino uint64 }

// errUnseenLinks is a tracked plan finding a changed file with a name the
// tracker did not see written: only a walk finds that name.
var errUnseenLinks = errors.New("changed file has names the tracker did not see")

// fullWalkEvery bounds how long captures trust the tracker alone. A file
// written only through a shared mapping and never closed raises no event; a
// full walk this often still finds it.
const fullWalkEvery = 30 * time.Minute

// plan finds what a capture writes: by the paths the tracker saw written
// when it has seen every write, otherwise by walking the whole root. b is the
// base a delta builds on, nil for a full capture.
func (p *persister) plan(b *base) (*plan, bool, error) {
	p.settle(false)
	aside, lost := p.track.take()
	p.aside = aside
	p.walked = p.track.unusable()
	if p.walked == "" && time.Since(p.walkedAt) >= fullWalkEvery {
		p.walked = "due"
	}
	if p.walked == "" {
		out, err := p.planTracked(b, aside)
		if !errors.Is(err, errUnseenLinks) {
			return out, true, err
		}
		p.walked = "unseen links"
	}
	out, err := p.planWalk(b)
	if err == nil {
		p.walkedAt = time.Now()
		if p.track.reseed(lost, out) {
			p.aside = nil
		}
	}
	return out, false, err
}

// settle ends the current plan's hold on what it took from the tracker:
// rebased, a new base holds it and it is dropped; otherwise it goes back for
// the next plan.
func (p *persister) settle(rebased bool) {
	if rebased {
		p.track.rebase()
	} else if p.aside != nil {
		p.track.giveBack(p.aside)
	}
	p.aside = nil
}

// known returns the paths a plan over b compares by change time, and the
// change time from which they count as changed.
func (p *persister) known(b *base) (map[string]bool, int64) {
	if b == nil {
		return p.image, p.since
	}
	known := make(map[string]bool, len(p.image)+len(b.paths))
	for rel := range p.image {
		if !b.gone(rel) {
			known[rel] = true
		}
	}
	for rel := range b.paths {
		known[rel] = true
	}
	return known, b.since
}

// planWalk plans by walking the whole root.
func (p *persister) planWalk(b *base) (*plan, error) {
	since, known := p.since, p.image
	if b != nil {
		since = b.since
		known = make(map[string]bool, len(p.image)+len(b.paths))
		for rel := range p.image {
			if !b.gone(rel) {
				known[rel] = true
			}
		}
		for rel := range b.paths {
			known[rel] = true
		}
	}
	out := &plan{}
	seen := make(map[string]bool, len(known))
	h := fnv.New64a()
	err := p.walk(func(rel string, info fs.FileInfo) error {
		seen[rel] = true
		cur := p.stat(rel, info)
		if cur.ctime < since && (p.image[rel] || (b != nil && b.paths[rel])) {
			return nil
		}
		out.changed = append(out.changed, rel)
		out.states = append(out.states, cur)
		writeDigest(h, rel, cur)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for rel := range known {
		if !seen[rel] && !deletedAncestor(rel, known, func(dir string) bool { return seen[dir] }) && !p.present(rel, since) {
			out.deleted = append(out.deleted, rel)
		}
	}
	slices.Sort(out.deleted)
	for _, rel := range out.deleted {
		_, _ = h.Write([]byte("\x00deleted\x00" + rel))
	}
	out.digest = h.Sum64()
	return out, nil
}

// deletedAncestor reports whether a deleted path lies under a known directory
// that was deleted too, which already covers it: only the topmost deleted path
// is listed.
func deletedAncestor(rel string, known map[string]bool, seen func(dir string) bool) bool {
	for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
		if known[dir] && !seen(dir) {
			return true
		}
	}
	return false
}

// planTracked plans from the paths the tracker holds instead of a walk: the
// ones written since start or the last full walk (taken), the ones that walk
// found changed, and for a full capture what the base holds. Each is judged
// as the walk would judge it, in the walk's order, so the plan, and its
// digest, are the walk's. Volatile mounts are walked whole.
func (p *persister) planTracked(b *base, taken map[string]struct{}) (*plan, error) {
	known, since := p.known(b)
	cand := p.track.carriedPaths()
	if cand == nil {
		cand = map[string]struct{}{}
	}
	for rel := range taken {
		cand[rel] = struct{}{}
	}
	if b == nil && p.base != nil {
		for rel := range p.base.paths {
			cand[rel] = struct{}{}
		}
		for rel := range p.base.deleted {
			cand[rel] = struct{}{}
		}
	}
	for _, rel := range p.restoredPaths {
		cand[rel] = struct{}{}
	}
	for _, rel := range p.restoredDeleted {
		cand[rel] = struct{}{}
	}
	for _, from := range p.volatile {
		cand[from] = struct{}{}
		err := p.entries(from, func(rel string, _ fs.DirEntry) error {
			cand[rel] = struct{}{}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	order := make([]string, 0, len(cand))
	for rel := range cand {
		if rel != "." && rel != "" && !p.untracked(rel) {
			order = append(order, rel)
		}
	}
	// The walk's order: parents first, siblings by name.
	slices.SortFunc(order, func(a, b string) int {
		return strings.Compare(strings.ReplaceAll(a, "/", "\x00"), strings.ReplaceAll(b, "/", "\x00"))
	})

	dirs := map[string]bool{".": true}
	var isDir func(rel string) bool
	isDir = func(rel string) bool {
		if ok, done := dirs[rel]; done {
			return ok
		}
		ok := false
		if isDir(path.Dir(rel)) && !p.untracked(rel) {
			info, err := os.Lstat(filepath.Join(p.root, filepath.FromSlash(rel)))
			ok = err == nil && info.IsDir()
		}
		dirs[rel] = ok
		return ok
	}

	out := &plan{}
	h := fnv.New64a()
	var missing []string
	// names counts the candidates naming each multiply linked inode, and
	// linked holds the changed ones: a write through one name raises no
	// event for the others, so every name must be a candidate.
	names := map[inode]uint64{}
	linked := map[inode]uint64{}
	for _, rel := range order {
		var info fs.FileInfo
		if isDir(path.Dir(rel)) {
			if got, err := os.Lstat(filepath.Join(p.root, filepath.FromSlash(rel))); err == nil && keptType(got.Mode()) {
				info = got
			}
		}
		if info == nil {
			if known[rel] {
				missing = append(missing, rel)
			}
			continue
		}
		ino, nlink := linksOf(info)
		if nlink > 1 && !info.IsDir() {
			names[ino]++
		}
		cur := p.stat(rel, info)
		if cur.ctime < since && (p.image[rel] || (b != nil && b.paths[rel])) {
			continue
		}
		if nlink > 1 && !info.IsDir() {
			linked[ino] = nlink
		}
		out.changed = append(out.changed, rel)
		out.states = append(out.states, cur)
		writeDigest(h, rel, cur)
	}
	for ino, nlink := range linked {
		if names[ino] < nlink {
			return nil, errUnseenLinks
		}
	}
	for _, rel := range missing {
		if !deletedAncestor(rel, known, isDir) && !p.present(rel, since) {
			out.deleted = append(out.deleted, rel)
		}
	}
	slices.Sort(out.deleted)
	for _, rel := range out.deleted {
		_, _ = h.Write([]byte("\x00deleted\x00" + rel))
	}
	out.digest = h.Sum64()
	return out, nil
}

// mounts returns the volumes under the root a tracked capture walks whole:
// every mount but the root's own and the skipped ones. Only the real root has
// mounts to read.
func (p *persister) mounts() []string {
	if p.root != "/" {
		return nil
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		rel := strings.Trim(unescapeMount(fields[4]), "/")
		if rel == "" || p.untracked(rel) || slices.Contains(out, rel) {
			continue
		}
		out = append(out, rel)
	}
	slices.Sort(out)
	return out
}

// unescapeMount undoes mountinfo's octal escapes (\040 for a space).
func unescapeMount(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			n := 0
			valid := true
			for _, c := range s[i+1 : i+4] {
				if c < '0' || c > '7' {
					valid = false
					break
				}
				n = n*8 + int(c-'0')
			}
			if valid {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// present reports whether a path the walk did not keep is still the one
// there at since: the listing takes each type from its directory entry, so it
// can keep a special file the walk drops by its full mode, and that is no
// deletion. A node made since, such as a fifo put over an image file, replaced
// the path, and that is one.
func (p *persister) present(rel string, since int64) bool {
	info, err := os.Lstat(filepath.Join(p.root, filepath.FromSlash(rel)))
	return err == nil && statOf(info).ctime < since
}

func writeDigest(h io.Writer, rel string, e fileState) {
	_, _ = h.Write([]byte(rel))
	_, _ = h.Write([]byte{0})
	var buf [44]byte
	binary.LittleEndian.PutUint32(buf[0:], uint32(e.mode))
	binary.LittleEndian.PutUint64(buf[4:], uint64(e.size))
	binary.LittleEndian.PutUint64(buf[12:], uint64(e.mtime))
	binary.LittleEndian.PutUint64(buf[20:], uint64(e.ctime))
	binary.LittleEndian.PutUint32(buf[28:], e.uid)
	binary.LittleEndian.PutUint32(buf[32:], e.gid)
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(e.linkTarget))
}

// capture archives what differs and uploads it. A capture with nothing new
// since the last upload uploads nothing. An upload replaces its object whole,
// so a capture that fails part-way leaves the previous one in place.
func (p *persister) capture(ctx context.Context) (*Saved, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.settle(false)

	if p.deltas && p.base != nil {
		saved, err := p.captureDelta(ctx)
		if saved != nil || err != nil {
			return saved, err
		}
	}
	return p.captureFull(ctx)
}

// captureDelta uploads what changed since the base over the last delta. It
// returns nil, nil when a full capture should be made instead: the delta
// would be half the base or more, or the sidecar serves no delta object.
func (p *persister) captureDelta(ctx context.Context) (*Saved, error) {
	b := p.base
	began := time.Now()
	plan, tracked, err := p.plan(b)
	if err != nil {
		return nil, fmt.Errorf("walk: %w", err)
	}
	walked := time.Since(began)
	if p.restored != nil {
		// What the restore applied is the delta storage holds, whether or
		// not the filesystem has moved on from it; only an unchanged one
		// lets this plan skip the upload.
		b.delta = p.restoredSaved
		if p.unchangedSinceRestore(plan) {
			b.deltaDigest = plan.digest
		}
		p.restored, p.restoredPaths, p.restoredDeleted, p.restoredSaved = nil, nil, nil, nil
	}
	if b.delta == nil && len(plan.changed) == 0 && len(plan.deleted) == 0 {
		return b.total(), nil
	}
	if b.delta != nil && plan.digest == b.deltaDigest {
		return b.total(), nil
	}

	archive, size, err := p.archive(plan, b.saved.ETag)
	if err != nil {
		return nil, err
	}
	defer p.discard(archive)
	written := time.Since(began)
	if size*2 >= b.saved.Size {
		p.log.Info("persist: delta too large, capturing in full", "size", size, "baseSize", b.saved.Size)
		return nil, nil
	}
	etag, err := p.upload(ctx, archive, size, deltaObject)
	if errors.Is(err, errNoDelta) {
		p.deltas = false
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b.delta, b.deltaDigest = &Saved{ETag: etag, Size: size}, plan.digest
	p.log.Info("persist captured", "delta", true, "tracked", tracked, "walked", p.walked,
		"changed", len(plan.changed), "changedIn", changedIn(plan.changed), "deleted", len(plan.deleted),
		"size", size, "baseSize", b.saved.Size,
		"millis", time.Since(began).Milliseconds(), "walkMillis", walked.Milliseconds(),
		"writeMillis", (written - walked).Milliseconds(), "uploadMillis", (time.Since(began) - written).Milliseconds())
	return b.total(), nil
}

// changedIn counts changed paths by the directory two levels down that holds
// them, the most first and at most eight, so a capture's log shows where its
// changes are without listing them.
func changedIn(paths []string) []string {
	counts := map[string]int{}
	for _, rel := range paths {
		parts := strings.SplitN(rel, "/", 3)
		dir := parts[0]
		if len(parts) == 3 {
			dir += "/" + parts[1]
		}
		counts[dir]++
	}
	dirs := slices.Collect(maps.Keys(counts))
	slices.SortFunc(dirs, func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), strings.Compare(a, b))
	})
	out := make([]string, 0, min(len(dirs), 8))
	for _, dir := range dirs[:min(len(dirs), 8)] {
		out = append(out, fmt.Sprintf("%s=%d", dir, counts[dir]))
	}
	return out
}

// captureFull uploads everything that differs from the image over the last
// full capture. With deltas, it becomes the base the next ones build on, and
// a delta left in storage over the old base is never applied again.
func (p *persister) captureFull(ctx context.Context) (*Saved, error) {
	began := time.Now()
	since, err := p.clock()
	if err != nil {
		return nil, fmt.Errorf("read filesystem clock: %w", err)
	}
	plan, tracked, err := p.plan(nil)
	if err != nil {
		return nil, fmt.Errorf("walk: %w", err)
	}
	walked := time.Since(began)
	if p.restored != nil {
		if p.lastSaved == nil && p.unchangedSinceRestore(plan) {
			p.lastDigest, p.lastSaved = plan.digest, p.restoredSaved
		}
		p.restored, p.restoredPaths, p.restoredDeleted, p.restoredSaved = nil, nil, nil, nil
	}
	if p.lastSaved != nil && plan.digest == p.lastDigest {
		return p.lastSaved, nil
	}

	archive, size, err := p.archive(plan, "")
	if err != nil {
		return nil, err
	}
	defer p.discard(archive)
	written := time.Since(began)
	etag, err := p.upload(ctx, archive, size, "")
	if err != nil {
		return nil, err
	}
	saved := &Saved{ETag: etag, Size: size}
	p.lastDigest, p.lastSaved = plan.digest, saved
	p.log.Info("persist captured", "tracked", tracked, "walked", p.walked,
		"changed", len(plan.changed), "changedIn", changedIn(plan.changed), "deleted", len(plan.deleted), "size", size,
		"millis", time.Since(began).Milliseconds(), "walkMillis", walked.Milliseconds(),
		"writeMillis", (written - walked).Milliseconds(), "uploadMillis", (time.Since(began) - written).Milliseconds())
	if !p.deltas {
		return saved, nil
	}
	if p.base != nil && p.base.delta != nil {
		p.staleDelta = true
	}
	p.base = &base{saved: *saved, since: since, paths: set(plan.changed), deleted: set(plan.deleted)}
	// What the plan took is in the new base now: a delta over it needs only
	// what is written from here on, and a full capture reads the base's paths.
	p.settle(true)
	if p.staleDelta {
		p.retireDelta(ctx)
	}
	return p.base.total(), nil
}

// retireDelta writes an empty delta over the new base where storage still
// holds one over an older base. That one would never be applied again, but it
// would go on taking space and count in the sandbox's storage. A failure is
// only logged: the base is saved, and a stale delta is never applied.
func (p *persister) retireDelta(ctx context.Context) {
	empty := &plan{digest: fnv.New64a().Sum64()}
	archive, size, err := p.archive(empty, p.base.saved.ETag)
	if err == nil {
		defer p.discard(archive)
		var etag string
		if etag, err = p.upload(ctx, archive, size, deltaObject); err == nil {
			p.base.delta, p.base.deltaDigest, p.staleDelta = &Saved{ETag: etag, Size: size}, empty.digest, false
			return
		}
	}
	p.log.Warn("persist: old delta not retired", "error", err)
}

// archive writes a plan to a temporary file and returns it rewound, with its
// size. A delta names the base it builds on; a full capture passes "".
func (p *persister) archive(plan *plan, base string) (*os.File, int64, error) {
	archive, err := os.CreateTemp(p.tmpDir, tempPattern)
	if err != nil {
		return nil, 0, err
	}
	size, err := func() (int64, error) {
		if err := p.write(archive, plan, base); err != nil {
			return 0, err
		}
		size, err := archive.Seek(0, io.SeekEnd)
		if err != nil {
			return 0, err
		}
		_, err = archive.Seek(0, io.SeekStart)
		return size, err
	}()
	if err != nil {
		p.discard(archive)
		return nil, 0, err
	}
	return archive, size, nil
}

func (p *persister) discard(archive *os.File) {
	_ = archive.Close()
	_ = os.Remove(archive.Name())
}

// limitWriter fails writes past a byte limit.
type limitWriter struct {
	w     io.Writer
	limit int64
	n     int64
}

func (c *limitWriter) Write(b []byte) (int, error) {
	if c.limit > 0 && c.n+int64(len(b)) > c.limit {
		return 0, errTooLarge
	}
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func (p *persister) write(dst io.Writer, plan *plan, base string) error {
	buffered := bufio.NewWriterSize(&limitWriter{w: dst, limit: p.maxBytes}, 1<<20)
	zw, err := newCompressor(buffered)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			// Stops the encoder's goroutines; what it writes is discarded.
			_ = zw.Close()
		}
	}()
	tw := tar.NewWriter(zw)
	if base != "" {
		if err := tw.WriteHeader(&tar.Header{
			Name: baseName, Typeflag: tar.TypeReg, Mode: 0o600, Format: tar.FormatPAX, Size: int64(len(base)),
		}); err != nil {
			return err
		}
		if _, err := io.WriteString(tw, base); err != nil {
			return err
		}
	}
	for _, rel := range plan.changed {
		if err := p.add(tw, rel); err != nil {
			return err
		}
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: deletedName, Typeflag: tar.TypeReg, Mode: 0o600, Format: tar.FormatPAX,
		Size: int64(len(strings.Join(plan.deleted, "\n"))),
	}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, strings.Join(plan.deleted, "\n")); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	closed = true
	if err := zw.Close(); err != nil {
		return err
	}
	return buffered.Flush()
}

// add writes one path. A file that vanished or cannot be read since the plan
// is left out; one that changed size mid-read is written at its planned size.
func (p *persister) add(tw *tar.Writer, rel string) error {
	abs := filepath.Join(p.root, rel)
	info, err := os.Lstat(abs)
	if err != nil {
		return nil
	}
	var link string
	if info.Mode()&fs.ModeSymlink != 0 {
		if link, err = os.Readlink(abs); err != nil {
			return nil
		}
	}
	var file *os.File
	if info.Mode().IsRegular() {
		if file, err = os.Open(abs); err != nil {
			p.log.Warn("persist: unreadable file left out", "path", "/"+rel, "error", err)
			return nil
		}
		defer file.Close()
	}
	hdr, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return nil
	}
	hdr.Name = rel
	if info.IsDir() {
		hdr.Name += "/"
	}
	hdr.Uname, hdr.Gname = "", ""
	hdr.Format = tar.FormatPAX
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if file == nil {
		return nil
	}
	n, err := io.Copy(tw, io.LimitReader(file, hdr.Size))
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return err
		}
		var pathErr *fs.PathError
		if !errors.As(err, &pathErr) {
			return err // the archive failed, not the file
		}
	}
	if n < hdr.Size { // shrank while being read: pad to the size promised
		_, err = io.CopyN(tw, zeros{}, hdr.Size-n)
	}
	return err
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) {
	clear(b)
	return len(b), nil
}

// presign asks the sidecar for a URL for method on one of the sandbox's
// objects: the base (object "") or the delta. A sidecar that serves no delta
// answers errNoDelta.
func (p *persister) presign(ctx context.Context, method, object string) (string, error) {
	route := p.endpoint + "/presign"
	if object != "" {
		route = p.endpoint + "/" + object + "/presign"
	}
	body, _ := json.Marshal(map[string]string{"method": method})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, route, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("presign %s: %w", method, err)
	}
	defer resp.Body.Close()
	if object != "" && resp.StatusCode == http.StatusNotFound {
		return "", errNoDelta
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("presign %s: %d %s", method, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.URL == "" {
		return "", fmt.Errorf("presign %s: undecodable answer", method)
	}
	return out.URL, nil
}

func (p *persister) upload(ctx context.Context, body io.Reader, size int64, object string) (string, error) {
	url, err := p.presign(ctx, http.MethodPut, object)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = size // pre-signed PUTs take no chunked bodies
	req.Header.Set("Content-Type", "application/zstd")
	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("upload: %d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return resp.Header.Get("ETag"), nil
}

// restore extracts a capture over the root: the base when url is "", else
// the delta at url, which must build on base. It returns nil, nil when there
// is none: the first run of a persistent sandbox, or a base with no delta. S3
// answers a missing object 404 only to credentials that may list the bucket;
// without that it is a 403, which fails the restore rather than risk
// discarding a capture.
func (p *persister) restore(ctx context.Context, url, base string) (*Saved, *applied, error) {
	if url == "" {
		var err error
		if url, err = p.presign(ctx, http.MethodGet, ""); err != nil {
			return nil, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, nil, fmt.Errorf("download: %d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	counted := &counter{r: resp.Body}
	done, err := p.extract(counted, base)
	if err != nil {
		return nil, nil, err
	}
	return &Saved{ETag: resp.Header.Get("ETag"), Size: counted.n}, done, nil
}

// applied is what an extract wrote: the root-relative paths it restored, and
// the deletions in the archive.
type applied struct {
	paths   []string
	deleted []string
}

type counter struct {
	r io.Reader
	n int64
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	return n, err
}

// extract applies an archive to the root. A path that cannot be written is
// logged and left: the archive was made by this sandbox's own user, so that is
// a changed image or permission, and one file should not keep the rest of the
// sandbox from starting.
//
// A delta's first entry names the base it builds on: one that names another
// is refused with errStaleDelta before anything is written.
func (p *persister) extract(src io.Reader, base string) (*applied, error) {
	zr, err := newDecompressor(src)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer zr.Close()
	done := &applied{}
	// Directories known to exist, so each entry need not stat its parents.
	made := map[string]bool{}
	// Directories known not to be symlinks.
	safe := map[string]bool{}
	files := p.startWriters()
	defer files.stop()
	tr := tar.NewReader(zr)
	type dirState struct {
		abs   string
		mode  fs.FileMode
		mtime time.Time
	}
	var dirs []dirState
	var deleted []string
	failed := 0
	if base != "" {
		hdr, err := tr.Next()
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		named, err := io.ReadAll(io.LimitReader(tr, 1024))
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		if hdr.Name != baseName || string(named) != base {
			return nil, errStaleDelta
		}
	}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		if hdr.Name == deletedName {
			list, err := io.ReadAll(tr)
			if err != nil {
				return nil, fmt.Errorf("read archive: %w", err)
			}
			deleted = strings.Split(string(list), "\n")
			continue
		}
		rel, ok := cleanRel(hdr.Name)
		if !ok || p.skipped(rel) {
			continue
		}
		if rel, ok = p.relocate(rel, hdr.Typeflag == tar.TypeSymlink); !ok {
			continue
		}
		abs := filepath.Join(p.root, rel)
		if abs == p.self {
			continue
		}
		if err := p.underSymlink(rel, safe); err != nil {
			failed++
			p.log.Warn("persist: path not restored", "path", "/"+rel, "error", err)
			continue
		}
		delete(safe, abs)
		if files.under[rel] && hdr.Typeflag != tar.TypeDir {
			// A file or link replaces a directory files were sent into: they
			// must be written first, or one would land through the link.
			files.drain()
		}
		if hdr.Typeflag == tar.TypeReg && hdr.Size <= parallelFileMax {
			// Under gVisor each of a file's syscalls costs about as much as
			// writing it: the writers create files side by side.
			if err := p.makeParent(abs, made); err != nil {
				failed++
				p.log.Warn("persist: path not restored", "path", "/"+rel, "error", err)
				continue
			}
			delete(made, abs)
			body := make([]byte, hdr.Size)
			if _, err := io.ReadFull(tr, body); err != nil {
				return nil, fmt.Errorf("read archive: %w", err)
			}
			files.send(fileJob{hdr: hdr, abs: abs, rel: rel, body: body})
			done.paths = append(done.paths, rel)
			continue
		}
		if err := p.apply(hdr, abs, tr, made); err != nil {
			failed++
			p.log.Warn("persist: path not restored", "path", "/"+rel, "error", err)
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
			done.paths = append(done.paths, rel)
		}
		if hdr.Typeflag == tar.TypeDir {
			dirs = append(dirs, dirState{abs, archiveMode(hdr), hdr.ModTime})
		}
	}
	// Every file is written before anything is deleted or a directory's own
	// mode and times are set.
	if lost := files.wait(); len(lost) > 0 {
		failed += len(lost)
		done.paths = slices.DeleteFunc(done.paths, func(rel string) bool { return lost[rel] })
	}
	for _, name := range deleted {
		rel, ok := cleanRel(name)
		if !ok || p.skipped(rel) {
			continue
		}
		// The image's own workspace directory reads as deleted once the link
		// replaces it; that never deletes what the link points at.
		if p.moved.from != "" && rel == p.moved.from {
			continue
		}
		rel, _ = p.relocate(rel, false)
		done.deleted = append(done.deleted, rel)
		// RemoveAll never follows the final name, but it resolves the ones
		// before it: a symlink there would delete outside the root.
		err := p.underSymlink(rel, nil)
		if err == nil {
			err = os.RemoveAll(filepath.Join(p.root, rel))
		}
		if err != nil {
			failed++
			p.log.Warn("persist: path not deleted", "path", "/"+rel, "error", err)
		}
	}
	// Directory modes and times last: a directory stays writable while its
	// entries are restored, and writing into one moves its time.
	for _, dir := range slices.Backward(dirs) {
		// A later entry may have replaced the directory with a symlink; Chmod
		// and Chtimes would follow it.
		if info, err := os.Lstat(dir.abs); err != nil || !info.IsDir() {
			continue
		}
		if err := os.Chmod(dir.abs, dir.mode); err != nil {
			p.log.Warn("persist: directory mode not restored", "path", dir.abs, "error", err)
		}
		_ = os.Chtimes(dir.abs, dir.mtime, dir.mtime)
	}
	if failed > 0 {
		p.log.Warn("persist: restore incomplete", "failed", failed)
	}
	return done, nil
}

// makeParent makes the directory abs is in, unless made says it exists.
func (p *persister) makeParent(abs string, made map[string]bool) error {
	parent := filepath.Dir(abs)
	if made[parent] {
		return nil
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	made[parent] = true
	return nil
}

// parallelFileMax is the largest file a restore hands to its writers, read
// into memory first; a larger one is written as it is read.
const parallelFileMax = 1 << 20

// fileWriters is the count of files a restore creates at once.
const fileWriters = 16

type fileJob struct {
	hdr      *tar.Header
	abs, rel string
	body     []byte
}

// writers creates the files of a restore on several goroutines. Each entry of
// a capture names a path no other entry does, and its parent is made before
// it is sent, so the files it writes at once never touch each other.
type writers struct {
	jobs    chan fileJob
	wg      sync.WaitGroup
	pending sync.WaitGroup
	// under holds the directories of the files sent since the last drain.
	under map[string]bool
	mu    sync.Mutex
	lost  map[string]bool
	done  bool
}

func (p *persister) startWriters() *writers {
	w := &writers{jobs: make(chan fileJob, 2*fileWriters), under: map[string]bool{}, lost: map[string]bool{}}
	for range fileWriters {
		w.wg.Go(func() {
			for job := range w.jobs {
				if err := p.apply(job.hdr, job.abs, bytes.NewReader(job.body), nil); err != nil {
					p.log.Warn("persist: path not restored", "path", "/"+job.rel, "error", err)
					w.mu.Lock()
					w.lost[job.rel] = true
					w.mu.Unlock()
				}
				w.pending.Done()
			}
		})
	}
	return w
}

func (w *writers) send(job fileJob) {
	for dir := path.Dir(job.rel); dir != "." && !w.under[dir]; dir = path.Dir(dir) {
		w.under[dir] = true
	}
	w.pending.Add(1)
	w.jobs <- job
}

// drain returns once every file sent so far is written.
func (w *writers) drain() {
	w.pending.Wait()
	clear(w.under)
}

// wait returns once every file sent is written, with the ones that were not.
func (w *writers) wait() map[string]bool {
	w.stop()
	return w.lost
}

// stop ends the writers once they finish what was sent.
func (w *writers) stop() {
	if !w.done {
		w.done = true
		close(w.jobs)
		w.wg.Wait()
	}
}

// apply writes one entry at abs. With made, it makes the parent directory
// unless made holds it; without, the caller made it.
func (p *persister) apply(hdr *tar.Header, abs string, body io.Reader, made map[string]bool) error {
	if made != nil {
		if err := p.makeParent(abs, made); err != nil {
			return err
		}
	}
	mode := archiveMode(hdr)
	switch hdr.Typeflag {
	case tar.TypeDir:
		if info, err := os.Lstat(abs); err == nil && !info.IsDir() {
			if err := os.Remove(abs); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return err
		}
		made[abs] = true
		// Owner-writable until extract has restored what is inside; its own
		// mode is set after.
		if err := os.Chmod(abs, mode|0o700); err != nil {
			return err
		}
	case tar.TypeReg:
		// Unlink, never overwrite in place: a running binary cannot be written
		// (ETXTBSY), but its name can be replaced.
		if err := removeExisting(abs); err != nil {
			return err
		}
		delete(made, abs)
		f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(f, body)
		closeErr := f.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		if err := os.Chmod(abs, mode); err != nil { // past the umask
			return err
		}
	case tar.TypeSymlink:
		if err := removeExisting(abs); err != nil {
			return err
		}
		delete(made, abs)
		if err := os.Symlink(hdr.Linkname, abs); err != nil {
			return err
		}
	default:
		return nil
	}
	_ = os.Lchown(abs, hdr.Uid, hdr.Gid) // only root can give a file away
	if hdr.Typeflag == tar.TypeReg {
		_ = os.Chtimes(abs, hdr.ModTime, hdr.ModTime)
	}
	return nil
}

// archiveMode is the permission and special bits an entry restores with.
func archiveMode(hdr *tar.Header) fs.FileMode {
	return hdr.FileInfo().Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
}

// underSymlink refuses a path whose parent directories include a symlink. The
// capture walks without following links, so its names never pass through one;
// a link there now (in the image, or restored earlier from the same archive)
// would send a write or a delete somewhere else.
//
// safe, when not nil, holds directories already found to be real ones, so a
// restore stats each parent once rather than once per entry under it. Whoever
// replaces one of them must drop it.
func (p *persister) underSymlink(rel string, safe map[string]bool) error {
	dir := p.root
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, part)
		if safe[dir] {
			continue
		}
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("parent %s is a symlink", dir)
		}
		if safe != nil && info.IsDir() {
			safe[dir] = true
		}
	}
	return nil
}

func removeExisting(abs string) error {
	info, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return os.RemoveAll(abs)
	}
	return os.Remove(abs)
}

// cleanRel turns an archive name into a root-relative path, refusing any that
// would leave the root.
func cleanRel(name string) (string, bool) {
	rel := path.Clean(strings.TrimPrefix(name, "/"))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || name == "" {
		return "", false
	}
	return rel, true
}

func envInt(key string, fallback int64) (int64, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	var n int64
	if _, err := fmt.Sscan(v, &n); err != nil || n < 0 {
		return 0, fmt.Errorf("%s: want a non-negative integer, got %q", key, v)
	}
	return n, nil
}
