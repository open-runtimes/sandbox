package main

import (
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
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

// TestWarmHelper is not a test: TestWarm_RunsAnotherCommandAsTheShimWould
// runs the test binary as a warm agent through it, since that path execs.
func TestWarmHelper(t *testing.T) {
	fifo := os.Getenv("WARM_HELPER_FIFO")
	if fifo == "" {
		t.Skip("run as a warm agent by TestWarm_RunsAnotherCommandAsTheShimWould")
	}
	p := &persister{root: t.TempDir(), skip: defaultSkip(), tmpDir: t.TempDir(), log: slog.New(slog.DiscardHandler)}
	_, err := warm(slog.New(slog.DiscardHandler), fifo, p)
	t.Fatalf("warm returned instead of running the claim's command: %v", err)
}

// A claim that runs its own command gets it run as the shim would: through
// sh, with the claim's environment and working directory, and without the
// FIFO named to it. The claim is written and closed before the agent reads.
func TestWarm_RunsAnotherCommandAsTheShimWould(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "exec.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "ran")
	work := t.TempDir()

	helper := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWarmHelper$")
	helper.Env = append(os.Environ(), "WARM_HELPER_FIFO="+fifo, envWarmFIFO+"="+fifo)
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}

	// The agent holds the FIFO open from its start, so the claim's open does
	// not wait for its listing.
	var claim *os.File
	waitFor(t, func() bool {
		f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		claim = f
		return err == nil
	})
	if err := json.NewEncoder(claim).Encode(activation{
		Command:     `printf '%s|%s|%s' "$CLAIMED" "${` + envWarmFIFO + `-unset}" "$(pwd)" > ` + out,
		Environment: map[string]string{"CLAIMED": "yes"},
		WorkDir:     work,
	}); err != nil {
		t.Fatal(err)
	}
	_ = claim.Close()

	if err := helper.Wait(); err != nil {
		t.Fatalf("the claim's command failed or never ran: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the claim's command never ran: %v", err)
	}
	if want := "yes|unset|" + work; string(got) != want {
		t.Errorf("the command saw %q, want %q", got, want)
	}
}

// waitFor polls cond for up to 5 seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
