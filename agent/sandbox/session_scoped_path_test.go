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
		{name: "temp container", path: "/tmp/evener-sandbox-1234", want: true},
		{name: "temp container leaf", path: "/tmp/evener-sandbox-1234/tmp", want: true},
		{name: "scratch tree", path: "/tmp/evener-scratch-root/session", want: true},
		{name: "below a container leaf", path: "/var/tmp/evener-sandbox-1234/tmp/evener-upgrade-1", want: true},
		{name: "cleaned outside", path: "/tmp/evener-sandbox-1234/../elsewhere", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSessionScopedPath(tt.path); got != tt.want {
				t.Fatalf("IsSessionScopedPath(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}
