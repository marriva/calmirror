package logbuf

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

// TestLogBufKeepsLastLines is the whole contract of the ring: a long log stays
// bounded, the tail survives in order, and a line split across two writes is
// still one line.
func TestLogBufKeepsLastLines(t *testing.T) {
	b := New(3)
	if _, err := b.Write([]byte("a\nb\nc\nd\ne\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := b.String(), "c\nd\ne\n"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}

	// The buffer only ever reports the number of bytes it was given, as io.Writer
	// promises, even when it drops them.
	n, err := b.Write([]byte("f\ng\n"))
	if err != nil || n != 4 {
		t.Fatalf("Write returned (%d, %v), want (4, nil)", n, err)
	}
	if got, want := b.String(), "e\nf\ng\n"; got != want {
		t.Fatalf("String() after more lines = %q, want %q", got, want)
	}
}

// TestLogBufJoinsSplitLines covers a write that ends mid-line, which is what a
// logger does when it flushes a record in pieces. The unfinished line is
// visible — somebody is reading the log right now — and it joins the next write
// instead of becoming two lines.
func TestLogBufJoinsSplitLines(t *testing.T) {
	b := New(5)
	if _, err := b.Write([]byte("first\nsecond")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := b.String(), "first\nsecond\n"; got != want {
		t.Fatalf("String() with a pending line = %q, want %q", got, want)
	}
	if _, err := b.Write([]byte(" half\nthird\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := b.String(), "first\nsecond half\nthird\n"; got != want {
		t.Fatalf("String() after the line was completed = %q, want %q", got, want)
	}
}

// TestLogBufCountsPendingLineAgainstLimit keeps the limit honest: a line being
// written is a line already, so it must not push the buffer past its size.
func TestLogBufCountsPendingLineAgainstLimit(t *testing.T) {
	b := New(2)
	if _, err := b.Write([]byte("a\nb\nc")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := b.String(), "b\nc\n"; got != want {
		t.Fatalf("String() = %q, want the last two visible lines %q", got, want)
	}
}

// TestLogBufZeroSizedDiscards keeps a zero or negative log_lines from turning
// into a panic or an unbounded buffer: the web UI configured no lines, so none
// are kept.
func TestLogBufZeroSizedDiscards(t *testing.T) {
	for _, size := range []int{0, -1} {
		b := New(size)
		n, err := b.Write([]byte("anything\n"))
		if err != nil || n != 9 {
			t.Fatalf("New(%d).Write returned (%d, %v), want (9, nil)", size, n, err)
		}
		if got := b.String(); got != "" {
			t.Fatalf("New(%d).String() = %q, want empty", size, got)
		}
	}
}

// TestLogBufIsSafeForConcurrentUse is what makes the buffer usable as the
// process-wide log sink: several handlers log at once, and the web UI reads
// while they do.
func TestLogBufIsSafeForConcurrentUse(t *testing.T) {
	b := New(50)
	const writers, perWriter = 8, 100
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWriter {
				if _, err := fmt.Fprintf(b, "w%d-%d\n", w, i); err != nil {
					t.Errorf("Write: %v", err)
					return
				}
				_ = b.String()
			}
		}()
	}
	wg.Wait()

	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	if len(lines) != 50 {
		t.Fatalf("buffer kept %d lines, want 50", len(lines))
	}
	// Every kept line is complete: no interleaving of two writers inside one line.
	for _, line := range lines {
		if !strings.HasPrefix(line, "w") || strings.Count(line, "-") != 1 {
			t.Fatalf("corrupted line %q in the buffer", line)
		}
	}
}

// TestBufferIsAnIOWriter is the compile-time promise the logger depends on.
func TestBufferIsAnIOWriter(t *testing.T) {
	var sink io.Writer = New(1)
	if _, err := sink.Write([]byte("line\n")); err != nil {
		t.Fatalf("Write through io.Writer: %v", err)
	}
}
