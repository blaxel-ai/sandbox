//go:build linux

package process

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// A capped log file reads back zero bytes where its head was released. Those
// must never be served as output: a range starts at the first retained byte,
// and says so when an earlier offset was asked for.
func TestOutputRangeSkipsTheReleasedHead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout.log")
	content := bytes.Repeat([]byte("0123456789abcdef"), 4*pageSize/16) // four pages
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	capLogFile(path, int64(2*pageSize))

	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if info, _ := file.Stat(); residentBytes(info) >= info.Size() {
		t.Skip("the filesystem of the test's temporary directory cannot punch holes")
	}

	tests := []struct {
		name          string
		offset, limit int64
		wantOffset    int64
		wantLength    int64
		wantTruncated bool
	}{
		{"default starts at the retained head", -1, 0, int64(2 * pageSize), int64(2 * pageSize), false},
		{"released offset is moved forward", 0, 0, int64(2 * pageSize), int64(2 * pageSize), true},
		{"retained offset is kept", int64(3 * pageSize), 10, int64(3 * pageSize), 10, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := outputRange(file, tt.offset, tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			if r.Retained != int64(2*pageSize) || r.Size != int64(len(content)) {
				t.Fatalf("retained %d size %d", r.Retained, r.Size)
			}
			if r.Offset != tt.wantOffset || r.Length != tt.wantLength || r.Truncated != tt.wantTruncated {
				t.Fatalf("got offset %d length %d truncated %v", r.Offset, r.Length, r.Truncated)
			}
			got := make([]byte, r.Length)
			if _, err := io.ReadFull(r.File, got); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, content[r.Offset:r.Offset+r.Length]) {
				t.Fatalf("range holds %q", got[:min(len(got), 32)])
			}
		})
	}
}
