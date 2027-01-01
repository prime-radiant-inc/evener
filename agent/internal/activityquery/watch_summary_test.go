package activityquery

import (
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestSessionActivityWatchSummarySelection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		record        *jobstore.WatchRecord
		ended         []string
		owners        []string
		wantSelected  bool
		wantCompleted bool
		wantReceiver  string
	}{
		{
			name:         "active watch falls back to owner receiver",
			record:       &jobstore.WatchRecord{WatchID: "watch", Active: true},
			owners:       []string{"root"},
			wantSelected: true,
			wantReceiver: "root",
		},
		{
			name:         "active watch with explicit scoped receiver",
			record:       &jobstore.WatchRecord{WatchID: "watch", Active: true, ReceiverSessionID: "child"},
			owners:       []string{"root", "child"},
			wantSelected: true,
			wantReceiver: "child",
		},
		{
			name:         "active watch outside receiver scope",
			record:       &jobstore.WatchRecord{WatchID: "watch", Active: true, ReceiverSessionID: "other"},
			owners:       []string{"root"},
			wantReceiver: "",
		},
		{
			name:         "active watch outside owner scope",
			record:       &jobstore.WatchRecord{WatchID: "watch", Active: true},
			owners:       []string{"child"},
			wantReceiver: "",
		},
		{
			name:         "active watch remains active despite retained ended entry",
			record:       &jobstore.WatchRecord{WatchID: "watch", Active: true},
			ended:        []string{"watch"},
			owners:       []string{"root"},
			wantSelected: true,
			wantReceiver: "root",
		},
		{
			name:          "recorded ended watch counts completed",
			record:        &jobstore.WatchRecord{WatchID: "watch"},
			ended:         []string{"watch"},
			owners:        []string{"root"},
			wantSelected:  true,
			wantCompleted: true,
			wantReceiver:  "root",
		},
		{
			name:          "recorded ended watch with scoped receiver counts completed",
			record:        &jobstore.WatchRecord{WatchID: "watch", ReceiverSessionID: "child"},
			ended:         []string{"watch"},
			owners:        []string{"root", "child"},
			wantSelected:  true,
			wantCompleted: true,
			wantReceiver:  "child",
		},
		{
			name:         "recorded ended watch outside receiver scope",
			record:       &jobstore.WatchRecord{WatchID: "watch", ReceiverSessionID: "other"},
			ended:        []string{"watch"},
			owners:       []string{"root"},
			wantReceiver: "",
		},
		{
			name:         "inactive watch missing from retained ended history",
			record:       &jobstore.WatchRecord{WatchID: "watch"},
			owners:       []string{"root"},
			wantReceiver: "",
		},
		{
			name:         "missing watch record",
			owners:       []string{"root"},
			wantReceiver: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index := summaryJobIndex(1, "root")
			source := index.Jobs["root"]
			if tc.record != nil {
				source.Watches["watch"] = tc.record
			}
			source.Ended = append(source.Ended, tc.ended...)
			owners := summaryOwners(tc.owners...)

			selected, completed := source.SummarizeWatch("watch", "root", owners)
			if selected != tc.wantSelected || completed != tc.wantCompleted {
				t.Fatalf("SummarizeWatch = (%t, %t), want (%t, %t)", selected, completed, tc.wantSelected, tc.wantCompleted)
			}
			walk := &Walk{cutoffs: map[string]int64{"root": 1 << 62}, highwater: Key{At: "9999", ID: "zzz"}}
			record, receiver := walk.Watch(source, "root", Key{ID: "watch"}, owners)
			if (record != nil) != tc.wantSelected || receiver != tc.wantReceiver {
				t.Fatalf("Walk.Watch = (%v, %q), want selected %t receiver %q", record, receiver, tc.wantSelected, tc.wantReceiver)
			}
		})
	}
}
