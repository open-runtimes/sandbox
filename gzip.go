package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"runtime"
	"sync"
)

// gzipBlock is how much of a capture one gzip member holds. Deflate looks
// back 32 KiB at most, so members this large compress about as well as one
// stream does.
const gzipBlock = 1 << 20

// gzipWriter compresses a stream on several goroutines: every block becomes a
// gzip member of its own, and the members, written in order, are one gzip
// file (RFC 1952, section 2.2) that any gzip reader reads whole, as one stream.
//
// Reading the files to archive goes on in the caller meanwhile, so a capture
// takes about as long as the slower of the two rather than their sum.
type gzipWriter struct {
	dst   io.Writer
	level int
	buf   []byte
	sent  bool // a member was queued; a gzip file holds at least one

	blocks chan []byte // spare input blocks
	outs   sync.Pool   // spare output buffers

	jobs   chan *member // to the compressors
	queued chan *member // in stream order, to the writer
	wrote  chan error   // the writer's result
	pool   sync.WaitGroup
	failed chan struct{} // closed once the writer fails, so Write stops early
	err    error         // the writer's error, once failed is closed
	closed bool
}

type member struct {
	in    []byte
	out   *bytes.Buffer
	ready chan struct{}
	err   error
}

// newGzipWriter compresses to dst on every core the process may use. With
// one, it is a plain gzip writer: there is nothing to run alongside.
func newGzipWriter(dst io.Writer, level int) (io.WriteCloser, error) {
	n := runtime.GOMAXPROCS(0)
	if n < 2 {
		return gzip.NewWriterLevel(dst, level)
	}
	w := &gzipWriter{
		dst:    dst,
		level:  level,
		buf:    make([]byte, 0, gzipBlock),
		blocks: make(chan []byte, 3*n),
		jobs:   make(chan *member, n),
		queued: make(chan *member, 2*n),
		wrote:  make(chan error, 1),
		failed: make(chan struct{}),
	}
	for range n {
		w.pool.Go(w.compress)
	}
	go w.write()
	return w, nil
}

func (w *gzipWriter) compress() {
	var zw *gzip.Writer
	for m := range w.jobs {
		if out, ok := w.outs.Get().(*bytes.Buffer); ok {
			m.out = out
		} else {
			m.out = bytes.NewBuffer(make([]byte, 0, gzipBlock))
		}
		if zw == nil {
			zw, m.err = gzip.NewWriterLevel(m.out, w.level)
		} else {
			zw.Reset(m.out)
		}
		if m.err == nil {
			if _, m.err = zw.Write(m.in); m.err == nil {
				m.err = zw.Close()
			}
		}
		select {
		case w.blocks <- m.in[:0]:
		default:
		}
		m.in = nil
		close(m.ready)
	}
}

// write writes the members in order. After a failure it still waits for
// every member queued, so the compressors never block on it.
func (w *gzipWriter) write() {
	var err error
	for m := range w.queued {
		<-m.ready
		if err == nil {
			if err = m.err; err == nil {
				_, err = m.out.WriteTo(w.dst)
			}
		}
		if m.out != nil {
			m.out.Reset()
			w.outs.Put(m.out)
		}
		if err != nil && w.err == nil {
			w.err = err
			close(w.failed)
		}
	}
	w.wrote <- err
}

func (w *gzipWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("gzip writer closed")
	}
	written := 0
	for len(p) > 0 {
		select {
		case <-w.failed:
			return written, w.err
		default:
		}
		n := min(len(p), gzipBlock-len(w.buf))
		w.buf = append(w.buf, p[:n]...)
		p, written = p[n:], written+n
		if len(w.buf) == gzipBlock {
			w.send()
		}
	}
	return written, nil
}

func (w *gzipWriter) send() {
	m := &member{in: w.buf, ready: make(chan struct{})}
	w.sent = true
	select {
	case w.buf = <-w.blocks:
	default:
		w.buf = make([]byte, 0, gzipBlock)
	}
	w.queued <- m
	w.jobs <- m
}

// Close compresses what is left and waits for every member to be written. It
// may be called more than once; only the first call does anything.
func (w *gzipWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if len(w.buf) > 0 || !w.sent {
		w.send()
	}
	close(w.queued)
	close(w.jobs)
	w.pool.Wait()
	return <-w.wrote
}

// aheadBlock is how much one read ahead takes from the archive.
const aheadBlock = 256 << 10

// readAhead reads r on its own goroutine, a few blocks ahead of the caller:
// a restore then decompresses its archive while it writes the files.
func readAhead(r io.Reader) *aheadReader {
	a := &aheadReader{
		filled: make(chan []byte, 8),
		free:   make(chan []byte, 8),
		stop:   make(chan struct{}),
	}
	go a.fill(r)
	return a
}

type aheadReader struct {
	filled chan []byte
	free   chan []byte
	stop   chan struct{}
	cur    []byte
	last   []byte // the block cur is a part of, to hand back once read
	err    error  // what ended r, once filled is closed
	once   sync.Once
}

func (a *aheadReader) fill(r io.Reader) {
	defer close(a.filled)
	for {
		var buf []byte
		select {
		case buf = <-a.free:
		default:
			buf = make([]byte, aheadBlock)
		}
		// Not io.ReadFull: it reports an end mid-block as ErrUnexpectedEOF,
		// which a truncated archive reports too, and the two must not blur.
		n, err := 0, error(nil)
		for n < len(buf) && err == nil {
			var m int
			m, err = r.Read(buf[n:])
			n += m
		}
		if n > 0 {
			select {
			case a.filled <- buf[:n]:
			case <-a.stop:
				return
			}
		}
		if err != nil {
			a.err = err
			return
		}
	}
}

func (a *aheadReader) Read(p []byte) (int, error) {
	if len(a.cur) == 0 {
		if a.last != nil {
			select {
			case a.free <- a.last[:cap(a.last)]:
			default:
			}
			a.last = nil
		}
		buf, ok := <-a.filled
		if !ok {
			return 0, a.err
		}
		a.cur, a.last = buf, buf
	}
	n := copy(p, a.cur)
	a.cur = a.cur[n:]
	return n, nil
}

// Close stops reading ahead once the read in progress, if any, returns. It
// does not close the underlying reader.
func (a *aheadReader) Close() {
	a.once.Do(func() { close(a.stop) })
}
