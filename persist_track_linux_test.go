//go:build linux

package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// trackedSession starts a persister over a fresh image, with its tracker.
func trackedSession(t *testing.T) (*persister, string) {
	t.Helper()
	store := newFakeStore(t)
	root := image(t)
	for i := range 40 {
		writeFile(t, root, fmt.Sprintf("usr/lib/pkg%d/file%d", i%7, i), "image\n")
	}
	time.Sleep(20 * time.Millisecond)
	p := testPersister(t, root, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !p.track.usable() {
		t.Fatal("the tracker is not usable after start")
	}
	return p, root
}

// samePlan fails unless the tracked plan is the walk's, path for path.
func samePlan(t *testing.T, p *persister, b *base) {
	t.Helper()
	taken, _ := p.track.take()
	tracked, err := p.planTracked(b, taken)
	p.track.giveBack(taken)
	if err != nil {
		t.Fatal(err)
	}
	walked, err := p.planWalk(b)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tracked.changed, walked.changed) {
		t.Fatalf("changed:\n tracked %v\n walked  %v", tracked.changed, walked.changed)
	}
	if !slices.Equal(tracked.deleted, walked.deleted) {
		t.Fatalf("deleted:\n tracked %v\n walked  %v", tracked.deleted, walked.deleted)
	}
	if tracked.digest != walked.digest {
		t.Fatal("same paths, different digests")
	}
}

// What a sandbox typically does: edit image files, make trees, move and remove
// them, chmod, symlink. The tracked plan must match the walk after each step.
func TestTracker_PlanMatchesTheWalk(t *testing.T) {
	t.Parallel()
	p, root := trackedSession(t)
	steps := []func(){
		func() { writeFile(t, root, "etc/config", "edited\n") },
		func() { writeFile(t, root, "workspace/app/src/index.js", "x") },
		func() {
			for i := range 30 {
				writeFile(t, root, fmt.Sprintf("workspace/app/node_modules/m%d/deep/f%d.js", i%5, i), "m")
			}
		},
		func() { _ = os.Chmod(filepath.Join(root, "bin/tool"), 0o700) },
		func() { _ = os.RemoveAll(filepath.Join(root, "lib/old")) },
		func() { _ = os.Remove(filepath.Join(root, "usr/lib/pkg3/file3")) },
		func() {
			_ = os.Rename(filepath.Join(root, "workspace/app/node_modules"), filepath.Join(root, "workspace/nm"))
		},
		func() { writeFile(t, root, "workspace/nm/m1/deep/after-move.js", "late") },
		func() { _ = os.Rename(filepath.Join(root, "usr/lib/pkg5"), filepath.Join(root, "opt/pkg5")) },
		func() { _ = os.Symlink("/etc/config", filepath.Join(root, "workspace/link")) },
		func() { _ = os.Rename(filepath.Join(root, "usr/share/doc"), filepath.Join(root, "workspace/doc")) },
		func() { writeFile(t, root, "lib/old/a", "back\n") },
	}
	for i, step := range steps {
		step()
		t.Run(fmt.Sprint("step", i), func(t *testing.T) { samePlan(t, p, nil) })
	}
}

// Random writes, removes and renames, checked against the walk.
func TestTracker_RandomChangesMatchTheWalk(t *testing.T) {
	t.Parallel()
	p, root := trackedSession(t)
	rng := rand.New(rand.NewPCG(7, 11))
	var made []string
	pick := func() string {
		if len(made) > 0 && rng.IntN(2) == 0 {
			return made[rng.IntN(len(made))]
		}
		return fmt.Sprintf("usr/lib/pkg%d/file%d", rng.IntN(7), rng.IntN(40))
	}
	for round := range 8 {
		for range 25 {
			switch rng.IntN(5) {
			case 0, 1:
				rel := fmt.Sprintf("workspace/d%d/e%d/f%d", rng.IntN(4), rng.IntN(4), rng.IntN(50))
				writeFile(t, root, rel, "v")
				made = append(made, rel)
			case 2:
				rel := pick()
				if exists(root, rel) {
					writeFile(t, root, rel, strconv.Itoa(round))
				}
			case 3:
				_ = os.RemoveAll(filepath.Join(root, filepath.Dir(pick())))
			case 4:
				from := filepath.Dir(pick())
				_ = os.MkdirAll(filepath.Join(root, "workspace/moved"), 0o755)
				_ = os.Rename(filepath.Join(root, from), filepath.Join(root, "workspace/moved", strconv.Itoa(rng.IntN(1000))))
			}
		}
		t.Run(fmt.Sprint("round", round), func(t *testing.T) { samePlan(t, p, nil) })
	}
}

// A delta's tracked plan, over a base this session captured, matches the
// walk's too.
func TestTracker_DeltaPlanMatchesTheWalk(t *testing.T) {
	t.Parallel()
	store := newDeltaStore(t)
	root := image(t)
	p := testPersister(t, root, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "workspace/big", string(make([]byte, 64<<10)))
	writeFile(t, root, "etc/config", "edited\n")
	// The walk counts a path whose change time equals the capture's clock
	// as changed again; the tracker knows the capture took it. Keep the
	// writes a tick before the clock so both agree.
	time.Sleep(20 * time.Millisecond)
	if _, err := p.capture(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p.base == nil {
		t.Fatal("no base after the first capture")
	}
	time.Sleep(20 * time.Millisecond)
	writeFile(t, root, "workspace/small", "s")
	_ = os.Remove(filepath.Join(root, "lib/old/a"))
	_ = os.Remove(filepath.Join(root, "workspace/big"))
	samePlan(t, p, p.base)
	samePlan(t, p, nil)
}

// Lost events send the next plan back to the walk, and that walk makes the
// tracker usable again.
func TestTracker_LostEventsFallBackToTheWalk(t *testing.T) {
	t.Parallel()
	p, root := trackedSession(t)
	p.track.mu.Lock()
	p.track.lost++
	p.track.mu.Unlock()
	writeFile(t, root, "workspace/after-loss", "x")
	if _, tracked, err := p.plan(nil); err != nil || tracked {
		t.Fatalf("after a loss: tracked %v, err %v", tracked, err)
	}
	p.settle(false)
	if !p.track.usable() {
		t.Fatal("a walk with nothing lost did not make the tracker usable again")
	}
	writeFile(t, root, "workspace/later", "y")
	plan, tracked, err := p.plan(nil)
	p.settle(false)
	if err != nil || !tracked {
		t.Fatalf("after the walk: tracked %v, err %v", tracked, err)
	}
	for _, want := range []string{"workspace/after-loss", "workspace/later"} {
		if !slices.Contains(plan.changed, want) {
			t.Fatalf("plan lacks %s: %v", want, plan.changed)
		}
	}
}

// A warm pod can wait for a claim for longer than captures trust the tracker
// alone: the bound runs from the claim, so the first capture after it is
// still tracked.
func TestTracker_LongWarmWaitStaysTracked(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	root := image(t)
	time.Sleep(20 * time.Millisecond)
	p := testPersister(t, root, store)
	if err := p.prepare(); err != nil {
		t.Fatal(err)
	}
	p.walkedAt = p.walkedAt.Add(-2 * fullWalkEvery)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "workspace/claimed", "x")
	plan, tracked, err := p.plan(nil)
	p.settle(false)
	if err != nil || !tracked {
		t.Fatalf("after a long wait: tracked %v (walked %q), err %v", tracked, p.walked, err)
	}
	if !slices.Contains(plan.changed, "workspace/claimed") {
		t.Fatalf("plan lacks workspace/claimed: %v", plan.changed)
	}
	p.walkedAt = p.walkedAt.Add(-2 * fullWalkEvery)
	if _, tracked, err := p.plan(nil); err != nil || tracked || p.walked != "due" {
		t.Fatalf("past the bound: tracked %v, walked %q, err %v", tracked, p.walked, err)
	}
	p.settle(false)
}

func TestUnescapeMount(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"/workspace":      "/workspace",
		`/mnt/my\040disk`: "/mnt/my disk",
		`/a\134b`:         `/a\b`,
		`/trailing\04`:    `/trailing\04`,
	} {
		if got := unescapeMount(in); got != want {
			t.Errorf("unescapeMount(%q) = %q, want %q", in, got, want)
		}
	}
}

// Replacing a path that is never captured still moves its directory's times,
// which a capture keeps.
func TestTracker_SkippedChildMovesItsDirectory(t *testing.T) {
	t.Parallel()
	p, root := trackedSession(t)
	writeFile(t, root, "etc/hosts", "127.0.0.1 sandbox\n")
	walked, err := p.planWalk(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(walked.changed, "etc") {
		t.Fatalf("the walk does not keep etc: %v", walked.changed)
	}
	samePlan(t, p, nil)
}

// A write through one name of an image file with two names raises no event
// for the other: the capture walks, and keeps both.
func TestTracker_UnseenLinkFallsBackToTheWalk(t *testing.T) {
	t.Parallel()
	store := newFakeStore(t)
	root := image(t)
	if err := os.Link(filepath.Join(root, "etc/config"), filepath.Join(root, "usr/config")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	p := testPersister(t, root, store)
	if err := p.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "etc/config", "edited\n")

	out, tracked, err := p.plan(nil)
	if err != nil {
		t.Fatal(err)
	}
	if tracked {
		t.Fatal("planned from the tracker with a name it never saw written")
	}
	if !slices.Contains(out.changed, "usr/config") || !slices.Contains(out.changed, "etc/config") {
		t.Fatalf("changed %v, want both names", out.changed)
	}
}

// Links made in the session are all seen, so they stay tracked.
func TestTracker_LinksMadeInTheSessionStayTracked(t *testing.T) {
	t.Parallel()
	p, root := trackedSession(t)
	writeFile(t, root, "workspace/store/blob", "content")
	if err := os.MkdirAll(filepath.Join(root, "workspace/app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "workspace/store/blob"), filepath.Join(root, "workspace/app/blob")); err != nil {
		t.Fatal(err)
	}
	samePlan(t, p, nil)
}

func TestIsMarker(t *testing.T) {
	t.Parallel()
	if !isMarker(newMarker()) {
		t.Fatal("a new marker is not a marker")
	}
	for _, rel := range []string{
		syncPrefix + "1",
		syncPrefix + "notes.txt",
		"workspace/" + newMarker(),
		syncPrefix + "zz" + newMarker()[len(syncPrefix)+2:],
	} {
		if isMarker(rel) {
			t.Errorf("%q is taken for a marker", rel)
		}
	}
}
