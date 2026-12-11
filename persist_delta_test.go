package main

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// deltaSession saves a base holding a large incompressible file, so a small
// change makes a delta well under half of it.
func deltaSession(t *testing.T) (*persister, string, *fakeStore) {
	t.Helper()
	store := newDeltaStore(t)
	root := image(t)
	p := testPersister(t, root, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 256<<10)
	_, _ = rand.Read(big)
	writeFile(t, root, "workspace/big.bin", string(big))
	writeFile(t, root, "workspace/keep.txt", "keep\n")
	writeFile(t, root, "workspace/edit.txt", "before\n")
	writeFile(t, root, "workspace/drop.txt", "drop\n")
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 || store.deltaPutCount() != 0 {
		t.Fatalf("first capture: %d base and %d delta uploads, want 1 and 0", store.putCount(), store.deltaPutCount())
	}
	return p, root, store
}

func change(t *testing.T, root string) {
	t.Helper()
	writeFile(t, root, "workspace/edit.txt", "after\n")
	writeFile(t, root, "workspace/new/file.txt", "new\n")
	if err := os.Remove(filepath.Join(root, "workspace/drop.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "usr/share/doc/readme")); err != nil {
		t.Fatal(err)
	}
}

// After the first full capture, a capture uploads only what changed since it,
// and leaves the base alone.
func TestPersist_DeltaHoldsOnlyWhatChangedSinceTheBase(t *testing.T) {
	t.Parallel()
	p, root, store := deltaSession(t)
	change(t, root)

	saved, err := p.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if store.putCount() != 1 || store.deltaPutCount() != 1 {
		t.Fatalf("capture: %d base and %d delta uploads, want 1 and 1", store.putCount(), store.deltaPutCount())
	}
	names, deleted := store.deltaArchived(t)
	for _, want := range []string{baseName, "workspace/edit.txt", "workspace/new/file.txt"} {
		if !slices.Contains(names, want) {
			t.Errorf("delta lacks %s: %v", want, names)
		}
	}
	for _, unwanted := range []string{"workspace/big.bin", "workspace/keep.txt", "etc/config"} {
		if slices.Contains(names, unwanted) {
			t.Errorf("delta holds unchanged %s: %v", unwanted, names)
		}
	}
	slices.Sort(deleted)
	if !slices.Equal(deleted, []string{"usr/share/doc/readme", "workspace/drop.txt"}) {
		t.Errorf("delta deletes %v", deleted)
	}
	if saved.Size <= int64(len(store.object)) {
		t.Errorf("saved size %d leaves out the delta", saved.Size)
	}

	again, err := p.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if store.deltaPutCount() != 1 || *again != *saved {
		t.Fatalf("unchanged capture uploaded again: %d delta uploads, %+v", store.deltaPutCount(), again)
	}
}

// A resume applies the base, then the delta over it.
func TestPersist_ResumeAppliesTheDeltaOverTheBase(t *testing.T) {
	t.Parallel()
	p, root, store := deltaSession(t)
	change(t, root)
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}

	resumed := image(t)
	p2 := testPersister(t, resumed, store)
	if err := p2.start(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, resumed, "workspace/edit.txt"); got != "after\n" {
		t.Errorf("edit.txt: got %q", got)
	}
	if got := readFile(t, resumed, "workspace/new/file.txt"); got != "new\n" {
		t.Errorf("new/file.txt: got %q", got)
	}
	if got := readFile(t, resumed, "workspace/keep.txt"); got != "keep\n" {
		t.Errorf("keep.txt: got %q", got)
	}
	if exists(resumed, "workspace/drop.txt") || exists(resumed, "usr/share/doc/readme") {
		t.Error("a deletion in the delta was not applied")
	}

	// It starts in step with storage, and a change after goes in a delta.
	if _, err := p2.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 || store.deltaPutCount() != 1 {
		t.Fatalf("capture straight after resume: %d base and %d delta uploads, want 1 and 1",
			store.putCount(), store.deltaPutCount())
	}
	writeFile(t, resumed, "workspace/keep.txt", "kept\n")
	if _, err := p2.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 || store.deltaPutCount() != 2 {
		t.Fatalf("change after resume: %d base and %d delta uploads, want 1 and 2", store.putCount(), store.deltaPutCount())
	}
	names, _ := store.deltaArchived(t)
	for _, want := range []string{"workspace/keep.txt", "workspace/edit.txt", "workspace/new/file.txt"} {
		if !slices.Contains(names, want) {
			t.Errorf("delta after resume lacks %s: %v", want, names)
		}
	}

	third := image(t)
	p3 := testPersister(t, third, store)
	if err := p3.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, third, "workspace/keep.txt"); got != "kept\n" {
		t.Errorf("keep.txt after a second resume: got %q", got)
	}
	if got := readFile(t, third, "workspace/edit.txt"); got != "after\n" {
		t.Errorf("edit.txt after a second resume: got %q", got)
	}
}

// A resume with nothing in the delta's place starts from the base alone, and
// its next change is a delta.
func TestPersist_ResumeWithoutADelta(t *testing.T) {
	t.Parallel()
	_, _, store := deltaSession(t)

	resumed := image(t)
	p := testPersister(t, resumed, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 || store.deltaPutCount() != 0 {
		t.Fatalf("capture straight after resume: %d base and %d delta uploads", store.putCount(), store.deltaPutCount())
	}
	writeFile(t, resumed, "workspace/edit.txt", "after\n")
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 1 || store.deltaPutCount() != 1 {
		t.Fatalf("change after resume: %d base and %d delta uploads", store.putCount(), store.deltaPutCount())
	}
}

// A change as large as the base makes a new base, and the delta over the old
// one is never applied again.
func TestPersist_LargeChangeMakesANewBaseAndRetiresTheDelta(t *testing.T) {
	t.Parallel()
	p, root, store := deltaSession(t)
	writeFile(t, root, "workspace/later.txt", "only in the old delta\n")
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.deltaPutCount() != 1 {
		t.Fatalf("small change: %d delta uploads, want 1", store.deltaPutCount())
	}

	if err := os.Remove(filepath.Join(root, "workspace/later.txt")); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 256<<10)
	_, _ = rand.Read(big)
	writeFile(t, root, "workspace/big.bin", string(big))
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 2 || store.deltaPutCount() != 2 {
		t.Fatalf("large change: %d base and %d delta uploads, want 2 and 2 (the old delta retired)",
			store.putCount(), store.deltaPutCount())
	}
	if names, deleted := store.deltaArchived(t); !slices.Equal(names, []string{baseName}) || len(deleted) != 0 {
		t.Errorf("retired delta holds %v, deletes %v", names, deleted)
	}
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 2 || store.deltaPutCount() != 2 {
		t.Fatalf("unchanged after a new base: %d base and %d delta uploads", store.putCount(), store.deltaPutCount())
	}

	resumed := image(t)
	p2 := testPersister(t, resumed, store)
	if err := p2.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exists(resumed, "workspace/later.txt") {
		t.Error("a delta over an older base was applied")
	}
	if got := readFile(t, resumed, "workspace/big.bin"); got != string(big) {
		t.Error("big.bin is not the new base's")
	}
}

// A resume that finds a delta over another base leaves it out, and its first
// full capture retires it.
func TestPersist_StaleDeltaIsLeftOutAndRetired(t *testing.T) {
	t.Parallel()
	p, root, store := deltaSession(t)
	writeFile(t, root, "workspace/later.txt", "in the delta\n")
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.puts++ // the base is replaced from elsewhere: its ETag moves on
	store.mu.Unlock()

	resumed := image(t)
	p2 := testPersister(t, resumed, store)
	if err := p2.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exists(resumed, "workspace/later.txt") {
		t.Fatal("a delta over another base was applied")
	}
	big := make([]byte, 256<<10)
	_, _ = rand.Read(big)
	writeFile(t, resumed, "workspace/big.bin", string(big))
	if _, err := p2.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if names, _ := store.deltaArchived(t); !slices.Equal(names, []string{baseName}) {
		t.Errorf("stale delta not retired: %v", names)
	}
}

// A resume whose first capture is too large for a delta makes a new base and
// retires the delta it restored.
func TestPersist_ResumedDeltaIsRetiredByANewBase(t *testing.T) {
	t.Parallel()
	p, root, store := deltaSession(t)
	writeFile(t, root, "workspace/later.txt", "in the delta\n")
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}

	resumed := image(t)
	p2 := testPersister(t, resumed, store)
	if err := p2.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 256<<10)
	_, _ = rand.Read(big)
	writeFile(t, resumed, "workspace/big.bin", string(big))
	saved, err := p2.capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if store.putCount() != 2 || store.deltaPutCount() != 2 {
		t.Fatalf("large change after resume: %d base and %d delta uploads, want 2 and 2",
			store.putCount(), store.deltaPutCount())
	}
	if names, _ := store.deltaArchived(t); !slices.Equal(names, []string{baseName}) {
		t.Errorf("restored delta not retired: %v", names)
	}
	if want := int64(len(store.object) + len(store.delta)); saved.Size != want {
		t.Errorf("saved size %d, want %d", saved.Size, want)
	}
}
