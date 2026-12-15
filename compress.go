package main

import (
	"bufio"
	"compress/gzip"
	"io"
	"runtime"

	"github.com/klauspost/compress/zstd"
)

// newCompressor compresses a capture with zstd at its fastest level, on every
// core the process may use. Reading the files to archive goes on in the caller
// meanwhile, so a capture takes about as long as the slower of the two.
func newCompressor(dst io.Writer) (io.WriteCloser, error) {
	return zstd.NewWriter(dst,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(runtime.GOMAXPROCS(0)),
	)
}

// gzipMagic opens a gzip stream (RFC 1952), which captures were before zstd.
const gzipMagic = "\x1f\x8b"

// newDecompressor reads a capture. A zstd one decodes ahead on its own
// goroutines, so a restore decompresses its archive while it writes the files;
// one written as gzip, before captures moved to zstd, still reads. Close it to
// stop the goroutines.
func newDecompressor(src io.Reader) (io.ReadCloser, error) {
	buffered := bufio.NewReader(src)
	if head, _ := buffered.Peek(len(gzipMagic)); string(head) == gzipMagic {
		return gzip.NewReader(buffered)
	}
	zr, err := zstd.NewReader(buffered, zstd.WithDecoderConcurrency(0))
	if err != nil {
		return nil, err
	}
	return zr.IOReadCloser(), nil
}
