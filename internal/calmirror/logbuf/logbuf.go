// Package logbuf holds the tail of the process log in memory for the web UI.
//
// The mirror runs on a small box and its log lives in stdout, where the web
// page cannot reach it. A ring buffer of the last lines gives an operator the
// same view in the browser without a second logging pipeline: the standard
// logger writes to this buffer and to stdout through io.MultiWriter.
//
// The buffer is bounded by lines, not bytes, because that is what the UI shows:
// log_lines in the config file is a count of lines. A line still being written —
// a flush that ended mid-record — is shown as the last line and joins the next
// write instead of turning into a bogus extra line. The caller is a logger,
// whose records always end in a newline, so the unfinished fragment is bounded
// by the length of one record.
package logbuf

import (
	"bytes"
	"strings"
	"sync"
)

// Buffer keeps the last n lines written to it. It implements io.Writer and is
// safe for concurrent use: the log is written from every handler at once while
// the web UI reads it.
type Buffer struct {
	mu sync.Mutex

	// lines is a ring of complete lines, oldest at pos. Once full, the next line
	// overwrites pos and pos moves on.
	lines []string
	pos   int
	full  bool

	// pending is the tail of a record that has not seen its newline yet. It is
	// shown by String and completed by the next write.
	pending []byte

	limit int
}

// New returns a buffer of the last n lines. A non-positive n keeps nothing:
// the operator asked for no log, and a buffer that silently grew would be a
// worse answer than an empty page.
func New(n int) *Buffer {
	if n < 0 {
		n = 0
	}
	return &Buffer{limit: n}
}

// Write appends p to the buffer, keeping only the most recent lines. It always
// reports len(p) written: the caller is a logger that must not be told its log
// was dropped, and the truncation is the point of the buffer.
func (b *Buffer) Write(p []byte) (int, error) {
	written := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.limit == 0 {
		return written, nil
	}

	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			b.pending = append(b.pending, p...)
			return written, nil
		}
		line := string(b.pending) + string(p[:i])
		b.pending = b.pending[:0]
		b.push(strings.TrimSuffix(line, "\r"))
		p = p[i+1:]
	}
	return written, nil
}

// String returns the kept lines in order, each terminated by a newline, so the
// result is a log fragment a browser or a terminal can show as is.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	kept := b.snapshot()
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "\n") + "\n"
}

// snapshot returns the visible lines: the ring plus the unfinished line. The
// unfinished line counts against the limit, because it is already on screen.
//
// b.mu must be held.
func (b *Buffer) snapshot() []string {
	if b.limit == 0 {
		return nil
	}

	visible := make([]string, 0, b.limit+1)
	if b.full {
		visible = append(visible, b.lines[b.pos:]...)
		visible = append(visible, b.lines[:b.pos]...)
	} else {
		visible = append(visible, b.lines...)
	}
	if len(b.pending) > 0 {
		visible = append(visible, string(b.pending))
	}
	if over := len(visible) - b.limit; over > 0 {
		visible = visible[over:]
	}
	return visible
}

// push stores one complete line, overwriting the oldest when the ring is full.
//
// b.mu must be held.
func (b *Buffer) push(line string) {
	if len(b.lines) < b.limit {
		b.lines = append(b.lines, line)
		return
	}
	b.lines[b.pos] = line
	b.pos = (b.pos + 1) % b.limit
	b.full = true
}
