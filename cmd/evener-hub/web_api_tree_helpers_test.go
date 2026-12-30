package hub

import (
	"slices"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestUniqueStrings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   []string
		want []string
	}{
		{name: "nil", in: nil, want: nil},
		{name: "empty", in: []string{}, want: nil},
		{name: "empty values dropped", in: []string{"", "a", "", "b", ""}, want: []string{"a", "b"}},
		{name: "duplicates dropped in first-seen order", in: []string{"a", "b", "a", "c", "b"}, want: []string{"a", "b", "c"}},
		{name: "all unique", in: []string{"x", "y", "z"}, want: []string{"x", "y", "z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := uniqueStrings(tc.in); !slices.Equal(got, tc.want) {
				t.Fatalf("uniqueStrings(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFavoriteRemoteThreadRef(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		thread appwire.Thread
		want   appwire.Ref
		wantOK bool
	}{
		{
			name:   "evener ref",
			thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "remote:session1"}},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "session1"},
			wantOK: true,
		},
		{
			name:   "evener ref wins over source and id",
			thread: appwire.Thread{ID: "other", Source: "elsewhere", Evener: appwire.EvenerThread{Ref: "remote:session1"}},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "session1"},
			wantOK: true,
		},
		{
			name:   "an unparseable evener ref does not fall back to source and id",
			thread: appwire.Thread{ID: "thread-1", Source: "remote", Evener: appwire.EvenerThread{Ref: "not-a-valid-ref-format"}},
		},
		{
			name:   "source and id without an evener ref",
			thread: appwire.Thread{ID: "thread-1", Source: "remote"},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "thread-1"},
			wantOK: true,
		},
		{
			name:   "blank evener ref falls back to source and id",
			thread: appwire.Thread{ID: "thread-1", Source: "remote", Evener: appwire.EvenerThread{Ref: "  "}},
			want:   appwire.Ref{SourceID: "remote", ThreadID: "thread-1"},
			wantOK: true,
		},
		{
			name:   "no identity",
			thread: appwire.Thread{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := favoriteRemoteThreadRef(tc.thread)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("favoriteRemoteThreadRef = %+v, %v, want %+v, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// Each remote ref maps to the one source that owns it and whether that claim
// is complete. A ref claimed twice by one source is incomplete; a ref claimed
// by two sources has no owner.
func TestFavoriteRemoteOwnerships(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		threads []appwire.Thread
		want    map[string]favoriteRemoteOwnership
	}{
		{
			name:    "local threads are not remote",
			threads: []appwire.Thread{{ID: "t1", Source: "local", Evener: appwire.EvenerThread{Ref: "local:s1"}}},
			want:    map[string]favoriteRemoteOwnership{},
		},
		{
			name:    "one remote thread",
			threads: []appwire.Thread{{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}}},
			want:    map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1", complete: true}},
		},
		{
			name:    "blank source takes the ref's source",
			threads: []appwire.Thread{{ID: "t1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}}},
			want:    map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1", complete: true}},
		},
		{
			name: "different refs from different sources stay separate",
			threads: []appwire.Thread{
				{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
				{ID: "t2", Source: "remote2", Evener: appwire.EvenerThread{Ref: "remote2:s1"}},
			},
			want: map[string]favoriteRemoteOwnership{
				"remote1:s1": {sourceID: "remote1", complete: true},
				"remote2:s1": {sourceID: "remote2", complete: true},
			},
		},
		{
			name: "the same ref from two sources has no owner",
			threads: []appwire.Thread{
				{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
				{ID: "t2", Source: "remote2", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
			},
			want: map[string]favoriteRemoteOwnership{"remote1:s1": {}},
		},
		{
			name: "the same ref twice from one source is incomplete",
			threads: []appwire.Thread{
				{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
				{ID: "t2", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote1:s1"}},
			},
			want: map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1"}},
		},
		{
			name:    "a ref naming another source than the thread's is incomplete",
			threads: []appwire.Thread{{ID: "t1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "remote2:s1"}}},
			want:    map[string]favoriteRemoteOwnership{"remote2:s1": {sourceID: "remote1"}},
		},
		{
			name:    "an unparseable evener ref is incomplete",
			threads: []appwire.Thread{{ID: "s1", Source: "remote1", Evener: appwire.EvenerThread{Ref: "not-a-valid-ref-format"}}},
			want:    map[string]favoriteRemoteOwnership{"remote1:s1": {sourceID: "remote1"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := favoriteRemoteOwnerships(tc.threads)
			if len(got) != len(tc.want) {
				t.Fatalf("favoriteRemoteOwnerships = %+v, want %+v", got, tc.want)
			}
			for ref, want := range tc.want {
				if got[ref] != want {
					t.Fatalf("ownership of %q = %+v, want %+v (all: %+v)", ref, got[ref], want, got)
				}
			}
		})
	}
}
