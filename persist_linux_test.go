package main

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// A fifo is not captured, so one put over an image file deletes that file: a
// resumed sandbox must not get the image's file back. A fifo the image already
// had is no deletion.
func TestPersist_SpecialFileOverAnImageFileDeletesIt(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	root := image(t)
	if err := syscall.Mkfifo(filepath.Join(root, "etc/pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	p := testPersister(t, root, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(root, "etc/config")
	if err := os.Remove(abs); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(abs, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}

	_, deleted := store.archived(t)
	if !slices.Contains(deleted, "etc/config") {
		t.Errorf("capture kept an image file a fifo replaced: deleted %v", deleted)
	}
	if slices.Contains(deleted, "etc/pipe") {
		t.Errorf("capture deleted the image's own fifo: deleted %v", deleted)
	}
}
