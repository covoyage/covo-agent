package outputcapture

import (
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
)

const DrainTimeoutSeconds = 2

type Snapshot struct {
	Text          string
	TotalBytes    int64
	RetainedBytes int
	OmittedBytes  int64
}

// Buffer keeps a fixed prefix and rolling suffix. Write always consumes all
// bytes so reaching the retention cap never stops a pipe from draining.
type Buffer struct {
	mu       sync.Mutex
	limit    int
	head     []byte
	tail     []byte
	tailUsed int
	tailNext int
	total    int64
}

func New(limit int) *Buffer {
	if limit < 0 {
		panic("negative output capture limit")
	}
	return &Buffer{
		limit: limit, head: make([]byte, 0, (limit+1)/2), tail: make([]byte, limit/2),
	}
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	b.total += int64(n)
	head := min(cap(b.head)-len(b.head), len(p))
	b.head = append(b.head, p[:head]...)
	p = p[head:]
	if len(b.tail) == 0 || len(p) == 0 {
		return n, nil
	}
	if len(p) >= len(b.tail) {
		copy(b.tail, p[len(p)-len(b.tail):])
		b.tailUsed, b.tailNext = len(b.tail), 0
		return n, nil
	}
	first := copy(b.tail[b.tailNext:], p)
	copy(b.tail, p[first:])
	b.tailNext = (b.tailNext + len(p)) % len(b.tail)
	b.tailUsed = min(len(b.tail), b.tailUsed+len(p))
	return n, nil
}

func (b *Buffer) copyRange(start, length int) []byte {
	out := make([]byte, length)
	for i := range out {
		position := start + i
		if position < len(b.head) {
			out[i] = b.head[position]
		} else {
			position -= len(b.head)
			if b.tailUsed == len(b.tail) {
				position = (b.tailNext + position) % len(b.tail)
			}
			out[i] = b.tail[position]
		}
	}
	return out
}

func trimPrefixEnd(p []byte) []byte {
	for len(p) > 0 {
		r, n := utf8.DecodeLastRune(p)
		if r != utf8.RuneError || n != 1 {
			break
		}
		p = p[:len(p)-1]
	}
	return p
}

func trimSuffixStart(p []byte) []byte {
	for len(p) > 0 && !utf8.RuneStart(p[0]) {
		p = p[1:]
	}
	return p
}

// Snapshot's counts refer to original output bytes, excluding the omission
// marker and any UTF-8 replacement characters used for displaying binary data.
func (b *Buffer) Snapshot(limit int) Snapshot {
	if limit < 0 {
		panic("negative output snapshot limit")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	available := len(b.head) + b.tailUsed
	limit = min(limit, b.limit, available)
	snapshot := Snapshot{TotalBytes: b.total}
	if int64(limit) == b.total {
		snapshot.Text = strings.ToValidUTF8(string(b.copyRange(0, limit)), "\uFFFD")
		snapshot.RetainedBytes = limit
		return snapshot
	}
	headLength := (limit + 1) / 2
	head := trimPrefixEnd(b.copyRange(0, headLength))
	tail := trimSuffixStart(b.copyRange(available-(limit-headLength), limit-headLength))
	snapshot.RetainedBytes = len(head) + len(tail)
	snapshot.OmittedBytes = b.total - int64(snapshot.RetainedBytes)
	snapshot.Text = strings.ToValidUTF8(string(head), "\uFFFD") +
		fmt.Sprintf("\n...[omitted %d output bytes]...\n", snapshot.OmittedBytes) +
		strings.ToValidUTF8(string(tail), "\uFFFD")
	return snapshot
}
