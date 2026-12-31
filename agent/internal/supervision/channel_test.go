package supervision

import "testing"

func TestChannelClosed(t *testing.T) {
	t.Parallel()
	open := make(chan struct{})
	closed := make(chan struct{})
	close(closed)
	for _, tc := range []struct {
		name string
		ch   <-chan struct{}
		want bool
	}{
		{name: "nil", ch: nil, want: false},
		{name: "open", ch: open, want: false},
		{name: "closed", ch: closed, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ChannelClosed(tc.ch); got != tc.want {
				t.Fatalf("ChannelClosed(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}
}
