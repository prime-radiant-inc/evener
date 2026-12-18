// Package tailbuf keeps the last bytes written to it, for quoting the end of a
// child process's output in a failure report.
package tailbuf

import "sync"

// Buffer is an io.Writer that retains at most the last limit bytes written.
type Buffer struct {
	mu    sync.Mutex
	limit int
	// buf grows to limit bytes. Once full it is a ring whose oldest byte is at
	// start; start is 0 until then.
	buf     []byte
	start   int
	wrapped bool
}

// New returns a Buffer keeping the last limit bytes. A limit <= 0 discards
// everything.
func New(limit int) *Buffer {
	return &Buffer{limit: limit}
}

// Write never fails; bytes beyond the limit are dropped from the front.
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return len(p), nil
	}
	if len(p) >= b.limit {
		b.wrapped = b.wrapped || len(p) > b.limit || len(b.buf) > 0
		b.buf = append(b.buf[:0], p[len(p)-b.limit:]...)
		b.start = 0
		return len(p), nil
	}
	room := min(len(p), b.limit-len(b.buf))
	b.buf = append(b.buf, p[:room]...)
	rest := p[room:]
	if len(rest) > 0 {
		b.wrapped = true
	}
	for len(rest) > 0 {
		n := copy(b.buf[b.start:], rest)
		rest = rest[n:]
		b.start = (b.start + n) % b.limit
	}
	return len(p), nil
}

// String returns the retained bytes, oldest first.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf[b.start:]) + string(b.buf[:b.start])
}

// Wrapped reports whether any byte has been dropped.
func (b *Buffer) Wrapped() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.wrapped
}
