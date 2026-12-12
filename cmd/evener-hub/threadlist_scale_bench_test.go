package hub

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

// benchThreadListHub scaffolds the two halves of a production-shaped roster:
// liveEntries live rendezvous rows whose sessions also have past metas (the
// rows the past-metadata merge folds over), and pastOnly saved sessions
// beyond those. Metas live under projects/<id>/sessions/<id>.meta.json with
// valid identifier shapes, and the PastIndex is rebuilt over the projects/*
// glob exactly like hub_startup's. It serves both the scale benchmark and the
// small-row-count regression tests, so both share one fixture.
func benchThreadListHub(b testing.TB, liveEntries, pastOnly int) hubcore.WebConfig {
	b.Helper()
	root := b.TempDir()
	const perProject = 500
	writeMeta := func(n int, projectDir string) string {
		id, err := identifier.NewSessionID()
		if err != nil {
			b.Fatal(err)
		}
		meta := schema.SessionMeta{ID: id}
		meta.EnvInfo.WorkingDir = projectDir
		meta.CreatedAt = time.Unix(int64(n)*60, 0)
		meta.UpdatedAt = time.Unix(int64(n)*60, 0)
		if err := schema.SaveSessionMeta(projectDir, meta); err != nil {
			b.Fatal(err)
		}
		return id
	}
	total := liveEntries + pastOnly
	written := 0
	live := make([]hubcore.LiveEntry, 0, liveEntries)
	for project := 0; written < total; project++ {
		projectDir := filepath.Join(root, "projects", fmt.Sprintf("bench-project-%010d", project))
		for i := 0; i < perProject && written < total; i++ {
			id := writeMeta(written, projectDir)
			if written < liveEntries {
				// A daemon that runs one in-process child is the shape the
				// clone residual costs: the child id belongs to no row, so
				// every command answer stays where this fixture put it.
				child, err := identifier.NewSessionID()
				if err != nil {
					b.Fatal(err)
				}
				live = append(live, hubcore.LiveEntry{
					Entry: rendezvous.Entry{
						PID:       10000 + written,
						SessionID: id,
						ThreadID:  id,
						Endpoint:  "ws://127.0.0.1:1/rpc",
						Protocol:  appwire.ProtocolVersion,
						Agent:     "evener",
						Model:     "glm-5.3",
						Provider:  "lunaroute",
						StartedAt: time.Unix(int64(written)*60, 0),
					},
					SessionID:             id,
					Status:                appwire.ThreadStatusIdle,
					RunningSubagentIDs:    []string{child},
					RunningSubagentStates: map[string]string{child: appwire.ThreadStatusActive},
				})
			}
			written++
		}
	}
	past := newRebuiltPastIndex(b, filepath.Join(root, "projects", "*"))
	if got := len(past.All()); got != total {
		b.Fatalf("past index rebuilt %d entries, want %d", got, total)
	}
	return hubcore.WebConfig{Roster: hubcore.NewRosterWithEntries(live...), Past: past}
}

// BenchmarkThreadListRosterScale measures one full thread/list request over a
// hub-scale roster: the live rows' past-metadata merge, the saved-row leg,
// capability stamping, ordering, and project annotation, exactly as the
// federated refresher and the TUI request them.
func BenchmarkThreadListRosterScale(b *testing.B) {
	for _, bench := range []struct {
		live     int
		pastOnly int
	}{
		{live: 100, pastOnly: 100},
		{live: 600, pastOnly: 2000},
		{live: 600, pastOnly: 19000},
	} {
		b.Run(fmt.Sprintf("live=%d,past=%d", bench.live, bench.pastOnly), func(b *testing.B) {
			cfg := benchThreadListHub(b, bench.live, bench.pastOnly)
			registry := newHubSourceRegistry(cfg)
			params := appwire.ThreadListParams{SourceIDs: []string{"local"}, IncludeSubagents: true}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				resp, err := hubThreadList(ctx, cfg, registry, params)
				if err != nil {
					b.Fatal(err)
				}
				if len(resp.Data) == 0 {
					b.Fatal("empty list")
				}
			}
		})
	}
}
