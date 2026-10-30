package outputcapture

import (
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestBufferExactBoundHeadTailAndAccounting(t *testing.T) {
	buffer := New(16)
	for _, chunk := range []string{"HEAD----", strings.Repeat("x", 100000), "----TAIL"} {
		if n, err := buffer.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("capture stopped draining: n=%d err=%v", n, err)
		}
	}
	if cap(buffer.head)+len(buffer.tail) != 16 || len(buffer.head)+buffer.tailUsed != 16 {
		t.Fatal("collector exceeded its backing storage limit")
	}
	view := buffer.Snapshot(16)
	if view.RetainedBytes != 16 || view.TotalBytes != 100016 || view.OmittedBytes != 100000 ||
		!strings.HasPrefix(view.Text, "HEAD----") || !strings.HasSuffix(view.Text, "----TAIL") {
		t.Fatalf("wrong head/tail accounting: %+v", view)
	}
	preview := buffer.Snapshot(4)
	if preview.RetainedBytes != 4 || preview.OmittedBytes != preview.TotalBytes-4 ||
		!strings.HasPrefix(preview.Text, "HE") || !strings.HasSuffix(preview.Text, "IL") {
		t.Fatalf("preview lost original omission count: %+v", preview)
	}
}

func TestBufferUntruncatedAndUnicodeChunkBoundaries(t *testing.T) {
	for _, limit := range []int{0, 1, 2, 3, 5, 8, 16, 200} {
		buffer := New(limit)
		text := "开始😀" + strings.Repeat("中", 10) + "结尾😀"
		for _, value := range []byte(text) {
			buffer.Write([]byte{value})
		}
		view := buffer.Snapshot(limit)
		if !utf8.ValidString(view.Text) || view.RetainedBytes > limit || view.TotalBytes != int64(len(text)) ||
			int64(view.RetainedBytes)+view.OmittedBytes != view.TotalBytes {
			t.Fatalf("limit=%d invalid Unicode or accounting: %+v", limit, view)
		}
		if limit >= len(text) && (view.Text != text || view.OmittedBytes != 0) {
			t.Fatal("untruncated Unicode changed")
		}
	}
}

func TestBufferConcurrentSnapshotsAndWrites(t *testing.T) {
	buffer := New(1024)
	var workers sync.WaitGroup
	for range 4 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 1000 {
				buffer.Write([]byte("abcd"))
				view := buffer.Snapshot(100)
				if view.RetainedBytes > 100 || int64(view.RetainedBytes)+view.OmittedBytes != view.TotalBytes {
					t.Error("concurrent snapshot is inconsistent")
					return
				}
			}
		}()
	}
	workers.Wait()
	if buffer.Snapshot(1024).TotalBytes != 16000 {
		t.Fatal("concurrent writes were dropped from accounting")
	}
}
