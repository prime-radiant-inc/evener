package schema

import "testing"

const (
	scratchRootID     = "02wMz5Txv1C3Hut0M8GCeB"
	scratchDelegateID = "02wMz5Txv1C3Hut0M8GCeC"
)

// RestoredScratchDirSession names the session whose directory a session's
// scratch occupies: the recorded owner for a delegate that shares its
// parent's environment, the session itself in every other case. The hub
// serving a session's scratch depends on exactly this answer.
func TestSessionMeta_RestoredScratchDirSession(t *testing.T) {
	t.Parallel()
	const owner = "02wMz5Txv1C3Hut0M8GCeE"
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "a session that owns its scratch",
			meta: SessionMeta{ID: scratchRootID},
			want: scratchRootID,
		},
		{
			name: "a shared-environment delegate resolves through the recorded owner",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchTreeRootID: scratchRootID, ScratchDirSessionID: owner},
			want: owner,
		},
		{
			name: "an unparsable owner id is ignored",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchDirSessionID: "not a session id"},
			want: scratchDelegateID,
		},
		{
			name: "a blank owner on a delegate",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true},
			want: scratchDelegateID,
		},
	}
	for _, tc := range cases {
		if got := tc.meta.RestoredScratchDirSession(); got != tc.want {
			t.Errorf("%s: RestoredScratchDirSession() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// RestoredScratchTreeRoot names the tree a session's scratch lives in: the
// session itself for a root session, the recorded tree root for a delegate,
// and a delegate resumed on its own keeps the tree of the root that spawned
// it. Callers that reconstruct a scratch directory from meta depend on exactly
// this answer.
func TestSessionMeta_RestoredScratchTreeRoot(t *testing.T) {
	t.Parallel()
	const otherRoot = "02wMz5Txv1C3Hut0M8GCeF"
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "a root session owns its own tree",
			meta: SessionMeta{ID: scratchRootID, ScratchTreeRootID: otherRoot},
			want: scratchRootID,
		},
		{
			name: "a delegate keeps the recorded tree root",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchTreeRootID: scratchRootID},
			want: scratchRootID,
		},
		{
			name: "a resumed delegate falls back to the job tree root",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, JobTreeRootSessionID: scratchRootID},
			want: scratchRootID,
		},
		{
			name: "an unparsable tree root id is ignored",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true, ScratchTreeRootID: "not a session id"},
			want: scratchDelegateID,
		},
		{
			name: "a blank tree root on a delegate",
			meta: SessionMeta{ID: scratchDelegateID, IsSubagent: true},
			want: scratchDelegateID,
		},
	}
	for _, tc := range cases {
		if got := tc.meta.RestoredScratchTreeRoot(); got != tc.want {
			t.Errorf("%s: RestoredScratchTreeRoot() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
