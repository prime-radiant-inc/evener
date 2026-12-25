package hub

import "testing"

// A requested id matches a session when the strings are equal, when both name
// the same ref (a bare id is the local ref), or when a bare request names the
// thread of a local ref.
func TestSessionRefMatchesID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		requested string
		actual    string
		want      bool
	}{
		{name: "identical strings", requested: "local:s1", actual: "local:s1", want: true},
		{name: "local ref against the bare id", requested: "local:abc", actual: "abc", want: true},
		{name: "bare id against the local ref", requested: "abc", actual: "local:abc", want: true},
		{name: "different local sessions", requested: "local:s1", actual: "local:s2", want: false},
		{name: "bare id against a remote ref", requested: "abc", actual: "remote:abc", want: false},
		{name: "remote ref against the bare id", requested: "remote:abc", actual: "abc", want: false},
		{name: "same thread on different sources", requested: "remote1:abc", actual: "remote2:abc", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sessionRefMatchesID(tc.requested, tc.actual); got != tc.want {
				t.Fatalf("sessionRefMatchesID(%q, %q) = %v, want %v", tc.requested, tc.actual, got, tc.want)
			}
		})
	}
}
