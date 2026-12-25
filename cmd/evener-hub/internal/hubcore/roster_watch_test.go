package hubcore

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"primeradiant.com/evener/rendezvous"
)

// countingProber answers every probe and counts them.
type countingProber struct {
	fakeProber
	probes atomic.Int64
}

func (p *countingProber) Probe(entry rendezvous.Entry) ProbeResult {
	p.probes.Add(1)
	return p.fakeProber.Probe(entry)
}

// probesWatching returns how many probes Watch makes of a one-daemon run
// directory when the watcher reports events for the named files.
func probesWatching(t *testing.T, names ...string) int64 {
	t.Helper()
	dir := t.TempDir()
	writeRendezvous(t, dir, rendezvous.Entry{PID: 1001, Address: "127.0.0.1:50001"})
	prober := &countingProber{sessionID: "02wMz5Txv1C3Hut0M8GCeB"}
	r := NewRoster(dir, prober)
	w := &edgeWatcher{events: make(chan fsnotify.Event, len(names)), errors: make(chan error)}
	r.newWatcher = func() (rosterWatcher, error) { return w, nil }
	r.newTicker = func(time.Duration) rosterTicker { return edgeTicker{} }
	for _, name := range names {
		w.events <- fsnotify.Event{Name: filepath.Join(dir, name), Op: fsnotify.Create}
	}
	close(w.events)
	if err := r.Watch(context.Background()); err != nil {
		t.Fatal(err)
	}
	return prober.probes.Load()
}

func TestRosterWatchDoesNotProbeDaemonsForSocketEvents(t *testing.T) {
	idle := probesWatching(t)
	if got := probesWatching(t, "1001.sock", "1002.sock", "1003.sock"); got != idle {
		t.Fatalf("socket events cost %d probes, want the %d of a quiet directory", got, idle)
	}
	if got := probesWatching(t, "1001.sock", "1001.json"); got <= idle {
		t.Fatalf("an entry event cost %d probes, want a refresh beyond the initial %d", got, idle)
	}
}
