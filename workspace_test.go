package main

import (
	"archive/tar"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestMakeWorkspace_WithoutATargetMakesTheDirectory(t *testing.T) {
	t.Parallel()
	ws := filepath.Join(t.TempDir(), "workspace")
	if err := makeWorkspace(ws, ""); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(ws); err != nil || !info.IsDir() {
		t.Fatalf("workspace = %v, %v; want a directory", info, err)
	}
}

func TestMakeWorkspace_LinksTheWorkspaceToItsTarget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspace")
	target := filepath.Join(dir, "sandbox", "workspace")
	writeFile(t, ws, "from-image", "hidden\n") // what the image ships there

	for range 2 { // and again, as a restarted agent would
		if err := makeWorkspace(ws, target); err != nil {
			t.Fatal(err)
		}
	}
	if dest, err := os.Readlink(ws); err != nil || dest != target {
		t.Fatalf("workspace links to %q (%v), want %q", dest, err, target)
	}
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		t.Fatalf("target = %v, %v; want a directory", info, err)
	}
	if exists(target, "from-image") {
		t.Fatal("the image's workspace content should not follow it into the volume")
	}
}

// An archive saved while the workspace was the volume itself restores into
// the volume once the workspace is a link to it.
func TestPersist_RestoresAnOldWorkspaceThroughTheLink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := makeWorkspace(filepath.Join(root, "workspace"), filepath.Join(root, "sandbox", "workspace")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "sandbox", "workspace"), "old", "x")
	buf := archiveOf(t, "workspace/old\nworkspace\nworkspace/.cache",
		&tar.Header{Name: "workspace", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "workspace/src", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "workspace/src/main.go", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3},
		&tar.Header{Name: "etc/motd", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
	)

	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	p.moved.from, p.moved.to = "workspace", "sandbox/workspace"
	if _, err := p.extract(buf, ""); err != nil {
		t.Fatalf("extract: %v", err)
	}

	if dest, err := os.Readlink(filepath.Join(root, "workspace")); err != nil || dest != filepath.Join(root, "sandbox", "workspace") {
		t.Fatalf("the link was replaced: %q, %v", dest, err)
	}
	if !exists(filepath.Join(root, "sandbox", "workspace", "src"), "main.go") {
		t.Fatal("a workspace file was not restored into the volume")
	}
	if exists(filepath.Join(root, "sandbox", "workspace"), "old") {
		t.Fatal("a workspace deletion was not applied in the volume")
	}
	if !exists(filepath.Join(root, "etc"), "motd") {
		t.Fatal("a path outside the workspace was not restored")
	}
}

// A capture taken with the link in place holds the link itself, which a
// restore leaves to the agent: it must never land on the target.
func TestPersist_NeverRestoresTheWorkspaceLink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	target := filepath.Join(root, "sandbox", "workspace")
	if err := makeWorkspace(filepath.Join(root, "workspace"), target); err != nil {
		t.Fatal(err)
	}
	buf := archiveOf(t, "",
		&tar.Header{Name: "workspace", Typeflag: tar.TypeSymlink, Linkname: "/elsewhere", Mode: 0o777},
	)

	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	p.moved.from, p.moved.to = "workspace", "sandbox/workspace"
	if _, err := p.extract(buf, ""); err != nil {
		t.Fatalf("extract: %v", err)
	}
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		t.Fatalf("target = %v, %v; want the directory untouched", info, err)
	}
	if dest, _ := os.Readlink(filepath.Join(root, "workspace")); dest != target {
		t.Fatalf("workspace links to %q, want %q", dest, target)
	}
}

// A target the link would replace is refused before anything is removed.
func TestMakeWorkspace_RefusesATargetInsideTheWorkspace(t *testing.T) {
	t.Parallel()
	ws := filepath.Join(t.TempDir(), "workspace")
	writeFile(t, ws, "keep", "x")
	for _, target := range []string{ws, filepath.Join(ws, "inner"), filepath.Join(ws, "..inner")} {
		if err := makeWorkspace(ws, target); err == nil {
			t.Errorf("target %s: want an error", target)
		}
	}
	if !exists(ws, "keep") {
		t.Fatal("a refused target must leave the workspace alone")
	}
}

// Containment holds however the two paths are written.
func TestMakeWorkspace_RefusesANestedTargetGivenRelativeAndAbsolute(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "workspace"), "keep", "x")
	if err := makeWorkspace("workspace", filepath.Join(dir, "workspace", "inner")); err == nil {
		t.Fatal("want an error for a nested target")
	}
	if !exists(filepath.Join(dir, "workspace"), "keep") {
		t.Fatal("a refused target must leave the workspace alone")
	}
}

// An exclusion named through the workspace covers the same files under the
// target, where the capture finds them.
func TestPersist_WorkspaceExclusionsCoverTheTarget(t *testing.T) {
	t.Setenv("SANDBOX_PERSIST_ENDPOINT", "http://sidecar")
	t.Setenv("SANDBOX_PERSIST_EXCLUDE", "/workspace/node_modules,/root/.cache")
	t.Setenv(envWorkspace, "/workspace")
	t.Setenv(envWorkspaceTarget, "/sandbox/workspace")

	p, err := idlePersister(slog.New(slog.DiscardHandler)).configure()
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"workspace/node_modules/x", "sandbox/workspace/node_modules/x", "root/.cache/y"} {
		if !p.skipped(rel) {
			t.Errorf("%s should be skipped", rel)
		}
	}
	if p.skipped("sandbox/workspace/src/main.go") {
		t.Error("only the excluded paths are skipped")
	}
}

// A sibling whose name starts with ".." is outside the workspace.
func TestMakeWorkspace_AcceptsASiblingNamedLikeAParent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ws, target := filepath.Join(dir, "workspace"), filepath.Join(dir, "..volume")
	if err := makeWorkspace(ws, target); err != nil {
		t.Fatal(err)
	}
	if dest, err := os.Readlink(ws); err != nil || dest != target {
		t.Fatalf("workspace links to %q (%v), want %q", dest, err, target)
	}
}
