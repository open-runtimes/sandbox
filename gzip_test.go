package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"runtime"
	"testing"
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

// Whatever its size and however it is written, a stream compressed in
// members reads back whole through a plain gzip reader.
func TestGzipWriterRoundTrips(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("needs two cores to compress in parallel")
	}
	for _, size := range []int{0, 1, gzipBlock - 1, gzipBlock, gzipBlock + 1, 5*gzipBlock + 123} {
		want := noisy(size)
		var out bytes.Buffer
		w, err := newGzipWriter(&out, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := w.(*gzipWriter); !ok {
			t.Fatalf("size %d: got a %T, want the parallel writer", size, w)
		}
		// Odd write sizes, so blocks never line up with writes.
		for rest := want; len(rest) > 0; {
			n := min(len(rest), 77777)
			if _, err := w.Write(rest[:n]); err != nil {
				t.Fatalf("size %d: write: %v", size, err)
			}
			rest = rest[n:]
		}
		if err := w.Close(); err != nil {
			t.Fatalf("size %d: close: %v", size, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("size %d: second close: %v", size, err)
		}
		zr, err := gzip.NewReader(&out)
		if err != nil {
			t.Fatalf("size %d: open: %v", size, err)
		}
		got, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("size %d: read: %v", size, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("size %d: read back %d bytes that differ", size, len(got))
		}
	}
}

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

// A failing destination fails the writes that follow it, and the close.
func TestGzipWriterReportsAFailedWrite(t *testing.T) {
	if runtime.GOMAXPROCS(0) < 2 {
		t.Skip("needs two cores to compress in parallel")
	}
	w, err := newGzipWriter(failingWriter{errTooLarge}, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	data := noisy(gzipBlock)
	var failed error
	for range 64 {
		if _, failed = w.Write(data); failed != nil {
			break
		}
	}
	if !errors.Is(failed, errTooLarge) {
		t.Fatalf("write: got %v, want %v", failed, errTooLarge)
	}
	if err := w.Close(); !errors.Is(err, errTooLarge) {
		t.Fatalf("close: got %v, want %v", err, errTooLarge)
	}
}

type brokenReader struct {
	data []byte
	err  error
}

func (b *brokenReader) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, b.err
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

// Reading ahead hands over every byte, then the error that ended the source.
func TestReadAheadPassesDataAndError(t *testing.T) {
	want := noisy(3*aheadBlock + 5)
	broken := errors.New("connection reset")
	for _, end := range []error{io.EOF, io.ErrUnexpectedEOF, broken} {
		a := readAhead(&brokenReader{data: bytes.Clone(want), err: end})
		var got bytes.Buffer
		buf := make([]byte, 1000)
		var err error
		for {
			var n int
			n, err = a.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				break
			}
		}
		a.Close()
		if !bytes.Equal(got.Bytes(), want) {
			t.Fatalf("end %v: read %d bytes that differ", end, got.Len())
		}
		if !errors.Is(err, end) {
			t.Fatalf("end %v: got %v", end, err)
		}
	}
}

// A truncated archive fails its restore rather than restoring part of it.
func TestExtractFailsATruncatedArchive(t *testing.T) {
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
