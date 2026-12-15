package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// noisy returns n bytes that compress, but not to nothing.
func noisy(n int) []byte {
	r := rand.New(rand.NewPCG(1, 2))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + r.IntN(8))
	}
	return b
}

// Whatever its size, a compressed stream reads back whole.
func TestCompressorRoundTrips(t *testing.T) {
	t.Parallel()
	for _, size := range []int{0, 1, 1<<20 - 1, 5<<20 + 123} {
		want := noisy(size)
		var out bytes.Buffer
		w, err := newCompressor(&out)
		if err != nil {
			t.Fatal(err)
		}
		for rest := want; len(rest) > 0; {
			n := min(len(rest), 7919)
			if _, err := w.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := newDecompressor(&out)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("size %d: read back %d bytes that differ", size, len(got))
		}
	}
}

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

// A capture written as gzip, before captures moved to zstd, still restores.
func TestExtractReadsAGzipCapture(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "old", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
	_, _ = tw.Write([]byte("gz\n"))
	_ = tw.Close()
	_ = gz.Close()
	root := t.TempDir()
	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	if _, err := p.extract(&buf, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "old")); err != nil || string(got) != "gz\n" {
		t.Fatalf("read %q, %v", got, err)
	}
}

// A write that fails below the compressor fails the capture.
func TestCompressorReportsAFailedWrite(t *testing.T) {
	t.Parallel()
	w, err := newCompressor(failingWriter{errTooLarge})
	if err != nil {
		t.Fatal(err)
	}
	_, werr := w.Write(noisy(4 << 20))
	cerr := w.Close()
	if !errors.Is(errors.Join(werr, cerr), errTooLarge) {
		t.Fatalf("write %v, close %v; want %v", werr, cerr, errTooLarge)
	}
}

// A truncated archive fails its restore rather than restoring part of it.
func TestExtractFailsATruncatedArchive(t *testing.T) {
	t.Parallel()
	var files []*tar.Header
	for i := range 40 {
		files = append(files, &tar.Header{Name: fmt.Sprintf("f%d", i), Typeflag: tar.TypeReg, Mode: 0o644, Size: 64 << 10})
	}
	whole := archiveOf(t, "", files...).Bytes()
	p := &persister{root: t.TempDir(), log: slog.New(slog.DiscardHandler)}
	if _, err := p.extract(bytes.NewReader(whole[:len(whole)/2]), ""); err == nil {
		t.Fatal("a truncated archive restored without an error")
	}
}

// A restore writes many files side by side: each comes back with its content,
// mode and time, large ones included.
func TestExtractRestoresManyFiles(t *testing.T) {
	t.Parallel()
	var hdrs []*tar.Header
	when := time.Unix(1_700_000_000, 0)
	for i := range 300 {
		hdrs = append(hdrs, &tar.Header{
			Name: fmt.Sprintf("d%d/sub/f%d", i%9, i), Typeflag: tar.TypeReg,
			Mode: 0o640, Size: int64(i * 37), ModTime: when,
		})
	}
	hdrs = append(hdrs, &tar.Header{Name: "big", Typeflag: tar.TypeReg, Mode: 0o600, Size: parallelFileMax + 1, ModTime: when})
	root := t.TempDir()
	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	done, err := p.extract(archiveOf(t, "", hdrs...), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(done.paths) != len(hdrs) {
		t.Fatalf("restored %d paths, want %d", len(done.paths), len(hdrs))
	}
	for _, hdr := range hdrs {
		info, err := os.Stat(filepath.Join(root, hdr.Name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != hdr.Size || info.Mode().Perm() != fs.FileMode(hdr.Mode) || !info.ModTime().Equal(when) {
			t.Fatalf("%s: size %d mode %v time %v", hdr.Name, info.Size(), info.Mode(), info.ModTime())
		}
	}
}

// A link that replaces a directory files were just sent into never lets a
// later file through it.
func TestExtractNeverWritesThroughALinkThatReplacesADirectory(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	var hdrs []*tar.Header
	for i := range 64 {
		hdrs = append(hdrs, &tar.Header{Name: fmt.Sprintf("d/early%d", i), Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	}
	hdrs = append(hdrs,
		&tar.Header{Name: "d", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0o777},
		&tar.Header{Name: "d/late", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
	)
	p := &persister{root: root, log: slog.New(slog.DiscardHandler)}
	if _, err := p.extract(archiveOf(t, "", hdrs...), ""); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) > 0 {
		t.Fatalf("%d files landed through the link", len(entries))
	}
}
