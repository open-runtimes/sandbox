package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore stands in for the sidecar's presign routes and the S3 objects
// they sign for, held in memory: the base, and the delta when the store
// serves one (newDeltaStore), as a sidecar from before deltas does not.
type fakeStore struct {
	mu        sync.Mutex
	object    []byte
	puts      int
	delta     []byte
	deltaPuts int
	failGets  bool
	srv       *httptest.Server
}

func newFakeStore(t *testing.T) *fakeStore {
	t.Helper()
	return startFakeStore(t, false)
}

func newDeltaStore(t *testing.T) *fakeStore {
	t.Helper()
	return startFakeStore(t, true)
}

func startFakeStore(t *testing.T, deltas bool) *fakeStore {
	t.Helper()
	s := &fakeStore{}
	mux := http.NewServeMux()
	presign := func(object string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var ask struct{ Method string }
			if err := json.NewDecoder(r.Body).Decode(&ask); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"url": s.srv.URL + "/" + object + "?signed-for=" + ask.Method})
		}
	}
	mux.HandleFunc("POST /persist/presign", presign("object"))
	if deltas {
		mux.HandleFunc("POST /persist/delta/presign", presign("delta"))
	}
	serve := func(body *[]byte, puts *int, tag string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if r.URL.Query().Get("signed-for") != r.Method {
				http.Error(w, "signature does not match", http.StatusForbidden)
				return
			}
			etag := `"` + tag + strconv.Itoa(*puts) + `"`
			switch r.Method {
			case http.MethodGet:
				if s.failGets {
					http.Error(w, "boom", http.StatusInternalServerError)
					return
				}
				if *body == nil {
					http.Error(w, "NoSuchKey", http.StatusNotFound)
					return
				}
				w.Header().Set("ETag", etag)
				_, _ = w.Write(*body)
			case http.MethodPut:
				if r.ContentLength < 0 {
					http.Error(w, "chunked bodies are refused", http.StatusLengthRequired)
					return
				}
				*body, _ = io.ReadAll(r.Body)
				*puts++
				w.Header().Set("ETag", `"`+tag+strconv.Itoa(*puts)+`"`)
			}
		}
	}
	mux.HandleFunc("/object", serve(&s.object, &s.puts, ""))
	mux.HandleFunc("/delta", serve(&s.delta, &s.deltaPuts, "d"))
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *fakeStore) deltaPutCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deltaPuts
}

func (s *fakeStore) putCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts
}

// archived lists the entries of the stored capture and its deletion list.
func (s *fakeStore) archived(t *testing.T) (names, deleted []string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return entries(t, s.object)
}

// deltaArchived lists the entries of the stored delta and its deletion list.
func (s *fakeStore) deltaArchived(t *testing.T) (names, deleted []string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return entries(t, s.delta)
}

func entries(t *testing.T, object []byte) (names, deleted []string) {
	t.Helper()
	zr, err := newDecompressor(bytes.NewReader(object))
	if err != nil {
		t.Fatalf("open capture: %v", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, deleted
		}
		if err != nil {
			t.Fatalf("read capture: %v", err)
		}
		if hdr.Name == deletedName {
			body, _ := io.ReadAll(tr)
			if len(body) > 0 {
				deleted = strings.Split(string(body), "\n")
			}
			continue
		}
		names = append(names, hdr.Name)
	}
}

func postPersist(t *testing.T, srv *httptest.Server) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/persist", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func testPersister(t *testing.T, root string, store *fakeStore) *persister {
	t.Helper()
	p := &persister{
		endpoint: store.srv.URL + "/persist",
		root:     root,
		skip:     defaultSkip(),
		tmpDir:   t.TempDir(),
		client:   store.srv.Client(),
		log:      slog.New(slog.DiscardHandler),
	}
	t.Cleanup(func() { p.track.close() })
	return p
}

// image lays down what a sandbox image contains.
func image(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range map[string]string{
		"bin/tool":             "#!/bin/sh\necho tool\n",
		"etc/config":           "original\n",
		"usr/share/doc/readme": "docs\n",
		"lib/old/a":            "a\n",
		"lib/old/b":            "b\n",
		"proc/cpuinfo":         "kernel\n",
	} {
		writeFile(t, root, name, body)
	}
	if err := os.Chmod(filepath.Join(root, "bin/tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The filesystem stamps change times from a coarse clock: let it tick, so
	// the image predates the sandbox's start the way a real image does.
	time.Sleep(20 * time.Millisecond)
	return root
}

func writeFile(t *testing.T, root, name, body string) {
	t.Helper()
	abs := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, root, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func exists(root, name string) bool {
	_, err := os.Lstat(filepath.Join(root, name))
	return err == nil
}

// The whole round trip: a sandbox changes its image, is captured, and a fresh
// copy of the same image restored from that capture looks the same — then
// changes again, and a third sees both rounds.
func TestPersist_RoundTripsTheWritableFilesystem(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)

	// Arrange: first run of a persistent sandbox.
	first := image(t)
	p := testPersister(t, first, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}
	writeFile(t, first, "workspace/app/main.py", "print('hi')\n")
	writeFile(t, first, "etc/config", "changed\n")
	writeFile(t, first, "usr/lib/python3/site-packages/pkg/__init__.py", "") // a package install
	writeFile(t, first, "proc/self", "never kept\n")
	if err := os.Chmod(filepath.Join(first, "bin/tool"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(first, "usr/share/doc/readme")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(first, "lib/old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("app/main.py", filepath.Join(first, "workspace/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(first, "data/empty"), 0o750); err != nil {
		t.Fatal(err)
	}

	// Act
	saved, err := p.capture(t.Context())

	// Assert: only what changed, and only the topmost deletion.
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if saved.ETag != `"1"` || saved.Size == 0 {
		t.Fatalf("saved: got %+v", saved)
	}
	names, deleted := store.archived(t)
	for _, unchanged := range []string{"bin/", "proc/self", "proc/cpuinfo", "lib/old/a"} {
		if slices.Contains(names, unchanged) {
			t.Errorf("capture holds %s, which it should not: %v", unchanged, names)
		}
	}
	if !slices.Contains(names, "etc/config") || !slices.Contains(names, "workspace/app/main.py") || !slices.Contains(names, "bin/tool") {
		t.Errorf("capture is missing a change: %v", names)
	}
	if !slices.Equal(deleted, []string{"lib/old", "usr/share/doc/readme"}) {
		t.Errorf("deleted: got %v, want lib/old and usr/share/doc/readme", deleted)
	}

	// Act: resume on a fresh copy of the image.
	second := image(t)
	p2 := testPersister(t, second, store)
	if err := p2.start(t.Context()); err != nil {
		t.Fatalf("resume: %v", err)
	}

	// Assert
	if got := readFile(t, second, "etc/config"); got != "changed\n" {
		t.Errorf("etc/config: got %q", got)
	}
	if got := readFile(t, second, "workspace/link"); got != "print('hi')\n" {
		t.Errorf("symlink: got %q", got)
	}
	if info, err := os.Stat(filepath.Join(second, "bin/tool")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("bin/tool mode: got %v (%v), want 0700", info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Join(second, "data/empty")); err != nil || !info.IsDir() || info.Mode().Perm() != 0o750 {
		t.Errorf("empty dir: got %v (%v)", info, err)
	}
	for _, gone := range []string{"lib/old", "usr/share/doc/readme"} {
		if exists(second, gone) {
			t.Errorf("%s survived the restore", gone)
		}
	}
	if !exists(second, "usr/lib/python3/site-packages/pkg/__init__.py") {
		t.Error("an installed package was not restored")
	}
	if exists(second, "proc/self") {
		t.Error("a skipped path was restored")
	}

	// Act: a second round on the resumed sandbox, then a third sandbox.
	writeFile(t, second, "workspace/round2.txt", "two\n")
	if _, err := p2.capture(t.Context()); err != nil {
		t.Fatalf("second capture: %v", err)
	}
	third := image(t)
	if err := testPersister(t, third, store).start(t.Context()); err != nil {
		t.Fatalf("second resume: %v", err)
	}

	// Assert: captures are cumulative against the image, not the last run.
	if readFile(t, third, "workspace/round2.txt") != "two\n" || readFile(t, third, "etc/config") != "changed\n" || exists(third, "lib/old") {
		t.Error("the second capture lost the first round's changes")
	}
}

func TestPersist_UploadsNothingWhenNothingChanged(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	root := image(t)
	p := testPersister(t, root, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "workspace/a", "a")

	first, err := p.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	again, err := p.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 || *again != *first {
		t.Fatalf("unchanged capture: %d uploads, got %+v want %+v", store.putCount(), again, first)
	}

	// A resumed sandbox starts in step with storage.
	resumed := image(t)
	p2 := testPersister(t, resumed, store)
	if err := p2.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := p2.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 {
		t.Fatalf("a capture straight after restore uploaded again (%d uploads)", store.putCount())
	}
}

// resumedSession saves a session with new files, a symlink, a chmod and image
// deletions, then restores it into a fresh image.
func resumedSession(t *testing.T) (*persister, string, *fakeStore) {
	t.Helper()
	store := newFakeStore(t)
	first := image(t)
	p := testPersister(t, first, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, first, "workspace/app/main.py", "print('hi')\n")
	writeFile(t, first, "workspace/app/util.py", "x = 1\n")
	if err := os.Symlink("app/main.py", filepath.Join(first, "workspace/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(first, "bin/tool"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(first, "lib/old")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}

	resumed := image(t)
	p2 := testPersister(t, resumed, store)
	if err := p2.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return p2, resumed, store
}

// An image file rewritten to the same size with its old modification time put
// back still counts as changed: its change time moved, and nothing sets that
// back. Start lists the image by name, so no stat taken there could catch it.
func TestPersist_CapturesAChangeThatHidesItsModificationTime(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("only Linux has a change time; elsewhere the modification time stands in for it")
	}
	store := newFakeStore(t)
	root := image(t)
	p := testPersister(t, root, store)
	abs := filepath.Join(root, "etc/config")
	before, err := os.Stat(abs)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "etc/config", "changed!\n") // same length as "original\n"
	if err := os.Chtimes(abs, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}

	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}

	names, _ := store.archived(t)
	if !slices.Contains(names, "etc/config") {
		t.Fatalf("capture missed a rewrite with its modification time put back: %v", names)
	}
	if slices.Contains(names, "usr/share/doc/readme") {
		t.Errorf("capture holds an untouched image file: %v", names)
	}
}

func TestPersist_ResumedSessionUploadsNothingUntilItChanges(t *testing.T) {
	t.Parallel()
	p, _, store := resumedSession(t)

	saved, err := p.capture(t.Context())

	if err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 || saved.ETag != `"1"` {
		t.Fatalf("a capture straight after restore uploaded again: %d uploads, saved %+v", store.putCount(), saved)
	}
	if p.restored != nil {
		t.Fatal("the restore's record was kept past the first capture")
	}
}

func TestPersist_ResumedSessionUploadsWhatChangedSinceRestore(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, root string){
		"modified": func(t *testing.T, root string) {
			t.Helper()
			writeFile(t, root, "workspace/app/main.py", "print('bye')\n")
		},
		"created": func(t *testing.T, root string) {
			t.Helper()
			writeFile(t, root, "workspace/app/new.py", "")
		},
		"deleted": func(t *testing.T, root string) {
			t.Helper()
			if err := os.Remove(filepath.Join(root, "workspace/app/util.py")); err != nil {
				t.Fatal(err)
			}
		},
		"image path deleted": func(t *testing.T, root string) {
			t.Helper()
			if err := os.Remove(filepath.Join(root, "usr/share/doc/readme")); err != nil {
				t.Fatal(err)
			}
		},
		"chmod": func(t *testing.T, root string) {
			t.Helper()
			if err := os.Chmod(filepath.Join(root, "workspace/app/main.py"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, root, store := resumedSession(t)
			change(t, root)

			if _, err := p.capture(t.Context()); err != nil {
				t.Fatal(err)
			}

			if store.putCount() != 2 {
				t.Fatalf("a change since restore was not uploaded (%d uploads)", store.putCount())
			}
		})
	}
}

func TestPersist_SizeCapFailsTheCaptureAndKeepsTheLastOne(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	root := image(t)
	p := testPersister(t, root, store)
	p.maxBytes = 512
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "workspace/small", "x")
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatalf("small capture: %v", err)
	}

	big := make([]byte, 64<<10)
	for i := range big {
		big[i] = byte(i*7919 + i>>3) // poorly compressible
	}
	writeFile(t, root, "workspace/big", string(big))
	srv := httptest.NewServer(newServer(t.TempDir(), "/bin/sh", p))
	t.Cleanup(srv.Close)
	resp := postPersist(t, srv)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("over the cap: got %d, want 507", resp.StatusCode)
	}
	if store.putCount() != 1 {
		t.Fatalf("an oversized capture was uploaded (%d uploads)", store.putCount())
	}
	if entries, _ := os.ReadDir(p.tmpDir); len(entries) != 0 {
		t.Fatalf("temporary archive left behind: %v", entries)
	}
}

func TestPersist_RouteAnswersWhatWasSaved(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	root := image(t)
	p := testPersister(t, root, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "workspace/a", "a")
	srv := httptest.NewServer(newServer(t.TempDir(), "/bin/sh", p))
	t.Cleanup(srv.Close)

	resp := postPersist(t, srv)
	defer resp.Body.Close()
	var saved Saved
	if err := json.NewDecoder(resp.Body).Decode(&saved); err != nil || resp.StatusCode != http.StatusOK || saved.ETag != `"1"` {
		t.Fatalf("POST /persist: got %d %+v (%v)", resp.StatusCode, saved, err)
	}
}

func TestPersist_RouteAbsentWhenNotPersistent(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t)
	resp := postPersist(t, srv)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /persist on a plain sandbox: got %d", resp.StatusCode)
	}
}

// A failed download must stop the sandbox from starting: serving an empty
// filesystem would save over the only capture.
func TestPersist_FailedRestoreFailsTheStart(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	store.object = []byte("anything")
	store.failGets = true
	if err := testPersister(t, image(t), store).start(t.Context()); err == nil {
		t.Fatal("want a failed restore to fail the start")
	}
}

func TestPersist_RestoreRefusesPathsOutsideTheRoot(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	gz, err := newCompressor(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	for _, name := range []string{"../escape", "ok/../../escape2", "inside"} {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
		_, _ = tw.Write([]byte("x"))
	}
	_ = tw.Close()
	_ = gz.Close()

	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	if _, err := p.extract(&buf, ""); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if exists(parent, "escape") || exists(parent, "escape2") {
		t.Fatal("an archive path escaped the root")
	}
	if !exists(root, "inside") {
		t.Fatal("a safe path was not restored")
	}
}

// archiveOf builds a capture from tar entries, with an optional deletion list.
func archiveOf(t *testing.T, deleted string, headers ...*tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz, err := newCompressor(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	for _, hdr := range headers {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			_, _ = tw.Write(bytes.Repeat([]byte("x"), int(hdr.Size)))
		}
	}
	if deleted != "" {
		_ = tw.WriteHeader(&tar.Header{Name: deletedName, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(deleted))})
		_, _ = tw.Write([]byte(deleted))
	}
	_ = tw.Close()
	_ = gz.Close()
	return &buf
}

func TestPersist_RestoreNeverWritesOrDeletesThroughSymlinks(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside")
	writeFile(t, outside, "victim", "keep\n")
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// A link already in the image, and one the archive itself restores.
	if err := os.Symlink(outside, filepath.Join(root, "image-link")); err != nil {
		t.Fatal(err)
	}
	buf := archiveOf(t, "image-link/victim\narchive-link/victim",
		&tar.Header{Name: "archive-link", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0o777},
		&tar.Header{Name: "archive-link/planted", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
		&tar.Header{Name: "image-link/planted", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
	)

	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	if _, err := p.extract(buf, ""); err != nil {
		t.Fatalf("extract: %v", err)
	}

	if !exists(outside, "victim") {
		t.Fatal("a deletion followed a symlink out of the root")
	}
	if exists(outside, "planted") {
		t.Fatal("a write followed a symlink out of the root")
	}
	if target, err := os.Readlink(filepath.Join(root, "archive-link")); err != nil || target != outside {
		t.Fatalf("the symlink itself should be restored: %q, %v", target, err)
	}
}

func TestPersist_DirectoryMetadataNeverFollowsAReplacingSymlink(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	buf := archiveOf(t, "",
		&tar.Header{Name: "swap/", Typeflag: tar.TypeDir, Mode: 0o777},
		&tar.Header{Name: "swap", Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777},
	)

	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	if _, err := p.extract(buf, ""); err != nil {
		t.Fatalf("extract: %v", err)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o750 {
		t.Fatalf("symlink target mode changed: got %o, want 750", info.Mode().Perm())
	}
}

func TestPersist_RestoresIntoReadOnlyDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	buf := archiveOf(t, "",
		&tar.Header{Name: "locked/", Typeflag: tar.TypeDir, Mode: 0o555},
		&tar.Header{Name: "locked/file", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3},
	)

	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	if _, err := p.extract(buf, ""); err != nil {
		t.Fatalf("extract: %v", err)
	}

	if got := readFile(t, root, "locked/file"); got != "xxx" {
		t.Fatalf("file in a read-only directory: got %q", got)
	}
	info, err := os.Stat(filepath.Join(root, "locked"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o555 {
		t.Fatalf("directory mode: got %o, want 555", info.Mode().Perm())
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "locked"), 0o755) })
}

func TestPersist_NeverCapturesItsOwnArchive(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	root := image(t)
	p := testPersister(t, root, store)
	p.tmpDir = filepath.Join(root, "tmp")
	if err := os.MkdirAll(p.tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "tmp/notes", "keep me") // HOME is /tmp in a sandbox
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	names, _ := store.archived(t)
	for _, name := range names {
		if strings.HasPrefix(filepath.Base(name), ".sandbox-persist-") {
			t.Fatalf("the capture archived itself: %v", names)
		}
	}
	if !slices.Contains(names, "tmp/notes") {
		t.Fatalf("a file in the temporary directory was not kept: %v", names)
	}
}

func TestCleanRel(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"usr/bin/x":  "usr/bin/x",
		"/etc/x":     "etc/x",
		"a/./b/../c": "a/c",
		"dir/":       "dir",
	} {
		if got, ok := cleanRel(name); !ok || got != want {
			t.Errorf("cleanRel(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
	for _, name := range []string{"", ".", "..", "../x", "a/../../x"} {
		if _, ok := cleanRel(name); ok {
			t.Errorf("cleanRel(%q) accepted a path outside the root", name)
		}
	}
}

func TestChangedIn(t *testing.T) {
	t.Parallel()
	got := changedIn([]string{
		"usr", "usr/lib", "usr/lib/a", "usr/lib/b", "usr/lib/x/y",
		"root/.cache/go", "root/.cache/go/1", "tmp", "tmp/a",
	})
	want := []string{"usr/lib=3", "root/.cache=2", "tmp=2", "usr=2"}
	if !slices.Equal(got, want) {
		t.Fatalf("changedIn = %v, want %v", got, want)
	}
}
