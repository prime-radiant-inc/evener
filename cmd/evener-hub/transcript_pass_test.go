package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

func sortedTranscriptIDs(t *testing.T, count int) []string {
	t.Helper()
	ids := make([]string, count)
	for i := range ids {
		ids[i] = hubtest.SessionID(t)
	}
	slices.Sort(ids)
	return ids
}

func sortedTranscriptProjects(t *testing.T, root string) (string, string) {
	t.Helper()
	a, b := hubtest.ProjectDir(t, root, "a"), hubtest.ProjectDir(t, root, "b")
	return min(a, b), max(a, b)
}

func TestTranscriptCatchupPassBoundsAndRevisits(t *testing.T) {
	root := t.TempDir()
	first, second := sortedTranscriptProjects(t, root)
	ids := sortedTranscriptIDs(t, 131)
	prefix, suffix := ids[3:], ids[:3]
	if err := os.MkdirAll(schema.SessionsDir(first), 0o700); err != nil {
		t.Fatal(err)
	}
	for i, id := range prefix {
		data, err := json.Marshal(schema.SessionMeta{ID: id, UpdatedAt: time.Unix(int64(i), 0)})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(schema.SessionMetaPath(first, id), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pastEntryWithDetail(t, second, schema.SessionMeta{ID: suffix[0]})
	for _, id := range suffix[1:] {
		e := pastEntryWithDetail(t, second, schema.SessionMeta{ID: id, ParentSessionID: suffix[0]})
		w, err := transcript.NewWriter(pastTranscriptPath(e), transcript.Header{SessionID: id, ParentSessionID: suffix[0]})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "*"))
	installed, gen := past.Installed()
	original := slices.Clone(installed)
	path := filepath.Join(t.TempDir(), "cursor")
	var pass transcriptPass
	var visited, opened []string
	inspect := func(e hubcore.PastEntry) bool {
		visited = append(visited, e.Row().ID)
		return e.StateDir == second
	}
	attempt := func(e hubcore.PastEntry) (bool, error) {
		data, err := os.ReadFile(pastTranscriptPath(e))
		if err != nil {
			return false, err
		}
		header, err := transcript.DecodeHeader(data)
		if err == nil {
			opened = append(opened, header.SessionID)
		}
		return err == nil, err
	}
	for i, wake := range []struct {
		batch transcriptBatch
		ids   []string
		err   error
	}{
		{transcriptBatch{inspected: 128}, prefix, nil},
		{transcriptBatch{inspected: 2, attempted: 2, archived: 1}, suffix[:2], os.ErrNotExist},
		{transcriptBatch{inspected: 1, attempted: 1, archived: 1, wrapped: true}, suffix[2:], nil},
		{transcriptBatch{inspected: 128}, prefix, nil},
	} {
		if i == 1 {
			pass = transcriptPass{} // Restart after a whole wake of cheap skips.
		}
		visited = nil
		got, err := pass.run(t.Context(), past, path, transcriptBatch{}, inspect, attempt)
		if got != wake.batch || !errors.Is(err, wake.err) || !slices.Equal(visited, wake.ids) {
			t.Fatalf("batch=%+v err=%v visits=%d; want %+v err=%v visits=%d", got, err, len(visited), wake.batch, wake.err, len(wake.ids))
		}
	}
	if !slices.Equal(opened, suffix[1:]) {
		t.Fatalf("read histories %v", opened)
	}
	if _, current := past.Installed(); current != gen || !reflect.DeepEqual(installed, original) {
		t.Fatal("catch-up mutated the installed catalog")
	}
}

func TestTranscriptCatchupPassRecoveryBudget(t *testing.T) {
	dir := hubtest.ProjectDir(t, t.TempDir(), "recovery")
	ids := sortedTranscriptIDs(t, 3)
	for _, id := range ids {
		pastEntryWithDetail(t, dir, schema.SessionMeta{ID: id})
	}
	past := newRebuiltPastIndex(t, dir)
	var pass transcriptPass
	var visited []string
	eligible := func(hubcore.PastEntry) bool { return true }
	attempt := func(entry hubcore.PastEntry) (bool, error) {
		visited = append(visited, entry.Row().ID)
		return entry.Row().ID != ids[0], nil
	}
	for i := range 2 {
		batch, err := pass.run(t.Context(), past, filepath.Join(dir, "cursor"), transcriptBatch{attempted: 1}, eligible, attempt)
		if err != nil || batch.attempted != 2 || batch.archived != 1 || batch.wrapped != (i == 1) || !slices.Equal(visited, ids[:i+2]) {
			t.Fatalf("wake %d: %+v %v, attempts %v", i, batch, err, visited)
		}
	}
}

func TestTranscriptCatchupPassPressure(t *testing.T) {
	dir := hubtest.ProjectDir(t, t.TempDir(), "pressure")
	ids := sortedTranscriptIDs(t, 2)
	for _, id := range ids {
		pastEntryWithDetail(t, dir, schema.SessionMeta{ID: id})
	}
	past := newRebuiltPastIndex(t, dir)
	cursor := filepath.Join(t.TempDir(), "cursor")
	var visited []string
	eligible := func(hubcore.PastEntry) bool { return true }
	attempt := func(entry hubcore.PastEntry) (bool, error) {
		visited = append(visited, entry.Row().ID)
		if len(visited) == 1 {
			return true, &os.PathError{Op: "sync", Path: dir, Err: syscall.ENOSPC}
		}
		return true, nil
	}
	var pass transcriptPass
	batch, err := pass.run(t.Context(), past, cursor, transcriptBatch{}, eligible, attempt)
	if !errors.Is(err, syscall.ENOSPC) || batch.wrapped || batch.attempted != 1 || batch.archived != 0 || !slices.Equal(visited, ids[:1]) {
		t.Fatalf("storage pressure: %+v %v visits=%v", batch, err, visited)
	}
	pass = transcriptPass{}
	batch, err = pass.run(t.Context(), past, cursor, transcriptBatch{}, eligible, attempt)
	if err != nil || !batch.wrapped || !slices.Equal(visited, ids) {
		t.Fatalf("recovered: %+v %v visits=%v", batch, err, visited)
	}
}

func TestTranscriptCatchupPassRestartsAfterDeletedKey(t *testing.T) {
	dir := hubtest.ProjectDir(t, t.TempDir(), "resume")
	ids := sortedTranscriptIDs(t, 4)
	for _, id := range ids[1:] {
		pastEntryWithDetail(t, dir, schema.SessionMeta{ID: id})
	}
	path := filepath.Join(t.TempDir(), "cursor")
	if err := os.WriteFile(path, []byte(`{"project":`), 0o600); err != nil {
		t.Fatal(err)
	}
	previous, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var attempted []string
	inspect := func(hubcore.PastEntry) bool { return true }
	attempt := func(e hubcore.PastEntry) (bool, error) {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(previous, info) || info.Mode().Perm() != 0o600 {
			t.Fatalf("cursor not privately replaced before %s", e.Row().ID)
		}
		previous = info
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var key transcriptKey
		if err := json.Unmarshal(data, &key); err != nil || key.Project != dir || key.ID != e.Row().ID {
			t.Fatalf("cursor=%+v before %s err=%v", key, e.Row().ID, err)
		}
		attempted = append(attempted, e.Row().ID)
		return true, nil
	}
	var pass transcriptPass
	if _, err := pass.run(t.Context(), newRebuiltPastIndex(t, dir), path, transcriptBatch{}, inspect, attempt); err != nil || !slices.Equal(attempted, ids[1:3]) {
		t.Fatalf("attempted=%v err=%v", attempted, err)
	}
	if err := os.Remove(schema.SessionMetaPath(dir, ids[2])); err != nil {
		t.Fatal(err)
	}
	pastEntryWithDetail(t, dir, schema.SessionMeta{ID: ids[0]})
	past := newRebuiltPastIndex(t, dir)
	var restarted transcriptPass
	for _, want := range [][]string{ids[3:], ids[:2]} {
		attempted = nil
		if _, err := restarted.run(t.Context(), past, path, transcriptBatch{}, inspect, attempt); err != nil || !slices.Equal(attempted, want) {
			t.Fatalf("after restart attempted=%v want=%v err=%v", attempted, want, err)
		}
	}
}

func TestTranscriptCatchupPassProgressValidation(t *testing.T) {
	dir := hubtest.ProjectDir(t, t.TempDir(), "invalid")
	ids := sortedTranscriptIDs(t, 2)
	for _, id := range ids {
		pastEntryWithDetail(t, dir, schema.SessionMeta{ID: id})
	}
	past := newRebuiltPastIndex(t, dir)
	for _, tc := range []struct {
		id, padding string
	}{
		{ids[0] + "!", ""},
		{ids[0], strings.Repeat(" ", 64<<10)},
	} {
		path := filepath.Join(t.TempDir(), "cursor")
		data, err := json.Marshal(transcriptKey{dir, tc.id})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, tc.padding...), 0o600); err != nil {
			t.Fatal(err)
		}
		var pass transcriptPass
		var visited []string
		got, err := pass.run(t.Context(), past, path, transcriptBatch{}, func(e hubcore.PastEntry) bool {
			visited = append(visited, e.Row().ID)
			return false
		}, nil)
		want := ids
		if tc.id == ids[0] {
			want = ids[1:]
		}
		if err != nil || !got.wrapped || !slices.Equal(visited, want) {
			t.Fatalf("fresh pass visited=%v batch=%+v err=%v", visited, got, err)
		}
		data, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var key transcriptKey
		if err := json.Unmarshal(data, &key); err != nil || key.ID != ids[1] {
			t.Fatalf("recovered cursor=%+v err=%v", key, err)
		}
	}
}

func TestTranscriptCatchupPassFailedCheckpoint(t *testing.T) {
	dir := hubtest.ProjectDir(t, t.TempDir(), "checkpoint")
	ids := sortedTranscriptIDs(t, 2)
	for _, id := range ids {
		pastEntryWithDetail(t, dir, schema.SessionMeta{ID: id})
	}
	past := newRebuiltPastIndex(t, dir)
	path := filepath.Join(t.TempDir(), "cursor")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	var pass transcriptPass
	var attempted []string
	inspect := func(hubcore.PastEntry) bool { return true }
	attempt := func(e hubcore.PastEntry) (bool, error) {
		attempted = append(attempted, e.Row().ID)
		return true, nil
	}
	if got, err := pass.run(t.Context(), past, path, transcriptBatch{}, inspect, attempt); err == nil || got.attempted != 0 || len(attempted) != 0 {
		t.Fatalf("blocked save batch=%+v attempted=%v err=%v", got, attempted, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := pass.run(t.Context(), past, path, transcriptBatch{}, inspect, attempt); err != nil || !slices.Equal(attempted, ids) {
		t.Fatalf("repaired save attempted=%v err=%v", attempted, err)
	}
}

func TestTranscriptCatchupPassRefreshesAtWrap(t *testing.T) {
	root := t.TempDir()
	dir, other := sortedTranscriptProjects(t, root)
	ids := sortedTranscriptIDs(t, 8)
	behind, deleted, moved, changed, last := ids[0], ids[4], ids[5], ids[6], ids[7]
	for _, id := range []string{ids[1], ids[2], deleted, moved, changed, last} {
		pastEntryWithDetail(t, dir, schema.SessionMeta{ID: id})
	}
	past := newRebuiltPastIndex(t, filepath.Join(root, "*"))
	path := filepath.Join(t.TempDir(), "cursor")
	var pass transcriptPass
	var visited, attempted []string
	inspect := func(e hubcore.PastEntry) bool {
		visited = append(visited, e.Row().ID)
		if e.Row().ID == changed {
			past.UpdateMeta(changed, schema.SessionMeta{ID: changed, Revision: 2})
		}
		return true
	}
	attempt := func(e hubcore.PastEntry) (bool, error) {
		if e.Row().ID == last && e.Row().Revision != 2 {
			t.Fatalf("stale revision %d", e.Row().Revision)
		}
		attempted = append(attempted, e.Row().ID)
		return true, nil
	}
	if _, err := pass.run(t.Context(), past, path, transcriptBatch{}, inspect, attempt); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{deleted, moved} {
		if err := os.Remove(schema.SessionMetaPath(dir, id)); err != nil {
			t.Fatal(err)
		}
	}
	pastEntryWithDetail(t, other, schema.SessionMeta{ID: moved})
	for _, id := range []string{behind, ids[3], last} {
		pastEntryWithDetail(t, dir, schema.SessionMeta{ID: id})
	}
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	got, err := pass.run(t.Context(), past, path, transcriptBatch{}, inspect, attempt)
	if err != nil || got != (transcriptBatch{inspected: 4, attempted: 1, archived: 1, wrapped: true}) ||
		!slices.Equal(visited, []string{ids[1], ids[2], changed, last}) || !slices.Equal(attempted, []string{ids[1], ids[2], last}) {
		t.Fatalf("batch=%+v err=%v visited=%v attempted=%v", got, err, visited, attempted)
	}
	visited = nil
	got, err = pass.run(t.Context(), past, path, transcriptBatch{}, func(e hubcore.PastEntry) bool {
		visited = append(visited, e.Row().ID)
		return false
	}, attempt)
	if err != nil || !got.wrapped || !slices.Equal(visited, []string{behind, ids[1], ids[2], ids[3], changed, last, moved}) {
		t.Fatalf("wrap batch=%+v err=%v visited=%v", got, err, visited)
	}
}

func TestTranscriptCatchupPassCancellation(t *testing.T) {
	dir := hubtest.ProjectDir(t, t.TempDir(), "cancel")
	pastEntryWithDetail(t, dir, schema.SessionMeta{})
	past := newRebuiltPastIndex(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var pass transcriptPass
	path := filepath.Join(t.TempDir(), "cursor")
	inspect := func(hubcore.PastEntry) bool {
		cancel()
		return true
	}
	attempt := func(hubcore.PastEntry) (bool, error) {
		t.Fatal("started expensive work after cancellation")
		return false, nil
	}
	for _, inspected := range []int{1, 0} {
		got, err := pass.run(ctx, past, path, transcriptBatch{}, inspect, attempt)
		if !errors.Is(err, context.Canceled) || got.inspected != inspected {
			t.Fatalf("canceled batch=%+v err=%v", got, err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled inspection cursor: %v", err)
	}
}
