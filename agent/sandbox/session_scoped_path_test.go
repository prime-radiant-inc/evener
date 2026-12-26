package sandbox

import "testing"

func TestIsSessionScopedPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "empty", path: "", want: false},
		{name: "temp base", path: "/tmp", want: false},
		{name: "ordinary directory", path: "/Users/jesse/tmp", want: false},
		{name: "scratch tree", path: "/tmp/evener-1000/scratch/root/session", want: true},
		{name: "disposable scratch", path: "/tmp/evener-1000/disposable/123/x", want: true},
		{name: "temp tree", path: "/tmp/evener-1000/tmp/x", want: true},
		{name: "per-user directory itself", path: "/tmp/evener-1000", want: false},
		{name: "not a uid", path: "/tmp/evener-abc/tmp/x", want: false},
		{name: "no uid", path: "/tmp/evener-/tmp/x", want: false},
		{name: "older evener's scratch tree", path: "/tmp/evener-scratch-R/S", want: true},
		{name: "older evener's temp dir", path: "/tmp/evener-sandbox-123/tmp", want: true},
		{name: "unrecognized name", path: "/tmp/evener-other-R/S", want: false},
		{name: "below a temp dir", path: "/var/tmp/evener-1000/tmp/x/evener-upgrade-1", want: true},
		{name: "cleaned outside", path: "/tmp/evener-1000/tmp/x/../../../elsewhere", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSessionScopedPath(tt.path); got != tt.want {
				t.Fatalf("IsSessionScopedPath(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}
