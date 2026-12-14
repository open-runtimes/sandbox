package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// claim writes an activation to the FIFO, as the sidecar does.
func claim(t *testing.T, fifo string, act activation) {
	t.Helper()
	go func() {
		f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		_ = json.NewEncoder(f).Encode(act)
	}()
}

// A warm agent lists the image before its claim, then takes the claim's
// environment: the start that follows lists nothing, leaves out what the
// claim excludes, and captures as usual.
func TestWarm_ListsBeforeTheClaim(t *testing.T) {
	store := newFakeStore(t)
	root := image(t)
	fifo := filepath.Join(t.TempDir(), "exec.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Chdir(t.TempDir())
	t.Setenv(envWarmFIFO, fifo)
	t.Setenv("SANDBOX_PERSIST_ENDPOINT", "")
	t.Setenv("SANDBOX_PERSIST_EXCLUDE", "")

	p := testPersister(t, root, store)
	p.endpoint = ""
	claim(t, fifo, activation{
		Command: self,
		Environment: map[string]string{
			"SANDBOX_PERSIST_ENDPOINT": store.srv.URL + "/persist",
			"SANDBOX_PERSIST_EXCLUDE":  "lib/old",
		},
		WorkDir: dir,
	})

	// Act
	listed, err := warm(slog.New(slog.DiscardHandler), fifo, p)
	if err != nil {
		t.Fatalf("warm: %v", err)
	}
	if listed == nil || !listed.image["lib/old/a"] {
		t.Fatal("warm did not list the image ahead of the claim")
	}
	persist, err := listed.configure()
	if err != nil || persist == nil {
		t.Fatalf("configure: %v, %v", persist, err)
	}
	if err := persist.start(t.Context()); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Test for SUCCESS
	if _, set := os.LookupEnv(envWarmFIFO); set {
		t.Error("the FIFO is still named to what the sandbox runs")
	}
	if wd, _ := os.Getwd(); wd != dir {
		t.Errorf("working directory: got %s, want %s", wd, dir)
	}
	if persist.endpoint != store.srv.URL+"/persist" {
		t.Errorf("endpoint: got %q", persist.endpoint)
	}
	if persist.image["lib/old"] || persist.image["lib/old/a"] || !persist.image["bin/tool"] {
		t.Errorf("image after the claim's exclusions: lib/old %v, lib/old/a %v, bin/tool %v",
			persist.image["lib/old"], persist.image["lib/old/a"], persist.image["bin/tool"])
	}
	writeFile(t, root, "workspace/new", "x\n")
	saved, err := persist.capture(t.Context())
	if err != nil || saved == nil {
		t.Fatalf("capture: %v, %v", saved, err)
	}
}

func TestRunsSelf(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "agent")
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	for command, want := range map[string]bool{
		self:                true,
		" " + self + "\n":   true,
		link:                true,
		self + " --flag":    false,
		"sh -c 'npm start'": false,
		"/usr/bin/env":      false,
		"":                  false,
	} {
		if got := runsSelf(command); got != want {
			t.Errorf("runsSelf(%q): got %v, want %v", command, got, want)
		}
	}
}
