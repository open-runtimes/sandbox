package main

import (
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

// newDecompressor reads a capture. It decodes ahead on its own goroutines, so
// a restore decompresses its archive while it writes the files. Close it to
// stop them.
func newDecompressor(src io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(src, zstd.WithDecoderConcurrency(0))
}
