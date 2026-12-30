package jobview

import (
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// TestClampJobTailBytes covers all three branches of ClampPageBytes
func TestClampJobTailBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   int64
		want int
	}{
		{"zero", 0, jobOutputPageDefaultBytes},
		{"negative", -1, jobOutputPageDefaultBytes},
		{"max exceeded", jobOutputPageMaxBytes + 100, jobOutputPageMaxBytes},
		{"exact max", jobOutputPageMaxBytes, jobOutputPageMaxBytes},
		{"normal", 1024, 1024},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClampPageBytes(tc.in); got != tc.want {
				t.Fatalf("ClampPageBytes(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// TestJobOutputPageFromWindow keeps selected offsets distinct from storage bounds.
func TestJobOutputPageFromWindow(t *testing.T) {
	t.Parallel()
	w := jobstore.OutputWindowSnapshot{
		Content: []byte("hello"), Start: 0, End: 5, TotalBytes: 5, RetainedStart: 0,
	}
	got, found, err := OutputPageResult(w, true, nil)
	if err != nil || !found || got.Data != "hello" || got.TotalBytes != 5 || got.OffsetBytes != 0 || got.BytesReturned != 5 || got.Encoding != "utf8" {
		t.Fatalf("got = %+v", got)
	}

	w.Start, w.End, w.TotalBytes = 3, 8, 8
	w.RetainedStart = 1
	got, found, err = OutputPageResult(w, true, nil)
	if err != nil || !found || got.OffsetBytes != 3 || got.BytesReturned != 5 || got.RetainedStartBytes != 1 || got.OffsetBytes <= got.RetainedStartBytes {
		t.Fatalf("earlier retained output bounds = %+v, found=%v err=%v", got, found, err)
	}
}
