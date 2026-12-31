//go:build linux || darwin

package transcript

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/llm"
)

// TestIdleArchiveCost runs only with -args -- idle-cost synthetic [smoke].
// Substitute an absolute private directory of disposable copies named
// small.jsonl, medium.jsonl and large.jsonl for synthetic. Never point it at a
// store. Only the copies inside t.TempDir are aged, archived and appended to.
func TestIdleArchiveCost(t *testing.T) {
	if flag.Arg(0) != "idle-cost" {
		t.Skip("opt-in disposable archive cost proof")
	}
	input := flag.Arg(1)
	smoke := flag.NArg() == 3 && flag.Arg(2) == "smoke"
	if input != "synthetic" && !filepath.IsAbs(input) || flag.NArg() != 2 && !smoke {
		t.Fatal("usage: -args -- idle-cost {synthetic|/absolute/private/copies} [smoke]")
	}
	pairs := 30
	if smoke {
		pairs = 1
	}
	t.Logf("%s/%s synthetic=%t pairs_per_band=%d", runtime.GOOS, runtime.GOARCH, input == "synthetic", pairs)
	for _, band := range []struct {
		name      string
		low, high int64
	}{{"small", 1, 1 << 20}, {"medium", 1 << 20, 16 << 20}, {"large", 16 << 20, 64 << 20}} {
		t.Run(band.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(input, band.name+".jsonl")
			if input == "synthetic" {
				file = filepath.Join(dir, "source.jsonl")
				syntheticIdleCost(t, file, band.high-(64<<10))
			}
			f, err := identifier.OpenRegularNoFollow(file)
			checkCost(t, err)
			defer f.Close()
			info, err := f.Stat()
			checkCost(t, err)
			if info.Size() < band.low || info.Size() >= band.high || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Mode().Perm()&0077 != 0 {
				t.Fatal("need a single-link private file in this band")
			}
			c := idleCost{src: f, size: info.Size(), path: filepath.Join(dir, "trial.jsonl")}
			h := sha256.New()
			scan, err := Scan(t.Context(), io.TeeReader(f, h), DefaultMaxLineBytes, func(_ []byte, e Entry) error {
				c.next = max(c.next, e.Seq+1)
				return nil
			})
			checkCost(t, err)
			if scan.TornTail || scan.Header.SessionID == "" {
				t.Fatal("need a complete native history")
			}
			c.digest, c.session = h.Sum(nil), scan.Header.SessionID
			c.run(t, pairs)
		})
	}
}

// Input errors can contain private values, source paths or transcript text.
func checkCost(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("archive cost operation failed (%T)", err)
	}
}

func syntheticIdleCost(t *testing.T, path string, target int64) {
	at := time.Unix(1700000000, 0).UTC()
	w, err := NewWriter(path, Header{SessionID: "archive-cost", ProfileID: "synthetic", Model: "local", CreatedAt: at})
	checkCost(t, err)
	defer w.Close()
	w.SyncInterval = time.Hour
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; w.RecordedLength() < target; i++ {
		w.BeginExecution(fmt.Sprintf("turn_%d", i), false)
		id := fmt.Sprintf("call_%d", i)
		call := llm.Assistant("I'll check the package test timings.")
		call.Content = append(call.Content, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
			ID: id, Name: "exec_command", Arguments: []byte(`{"command":"go test ./..."}`),
		}})
		var out strings.Builder
		for j := range 480 {
			fmt.Fprintf(&out, "ok\tproject/pkg/%04d\t%d.%03ds\tcoverage: %d.%d%% of statements\n", j, rng.IntN(8), rng.IntN(1000), rng.IntN(100), rng.IntN(10))
		}
		for _, turn := range []schema.Turn{
			{Kind: schema.TurnUserInput, Message: llm.User(fmt.Sprintf("Check test coverage after change %d.", i))},
			{Kind: schema.TurnAssistant, Message: call},
			{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed(id, "exec_command", out.String(), false)},
			{Kind: schema.TurnAssistant, Message: llm.Assistant("All packages passed. Coverage varies by package.")},
			{Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted, CompletedAt: at.Add(4 * time.Second)}},
		} {
			turn.Timestamp = at
			at = at.Add(time.Second)
			place := PlaceSession
			if turn.Kind == schema.TurnCompletion {
				place = PlaceCompletion
			}
			_, err := w.Record(turn, RecordOptions{Door: DoorBuffered, Place: place})
			checkCost(t, err)
		}
	}
	checkCost(t, w.Close())
}

type idleCost struct {
	src           *os.File
	size          int64
	path, session string
	next          int
	digest        []byte

	plain, cold   idleTimings
	frames        int
	archiving     bool
	contender     *os.File
	blocked       time.Time
	wait, publish []time.Duration

	original, compressed, restored int64
	peakArchive, peakRestore       int64
	peakDisk, peakHeap             int64
}

type idleTimings struct {
	first, hot, ranges, cached []time.Duration
}

func (c *idleCost) run(t *testing.T, pairs int) {
	// Probe the release reservation on the trial filesystem before writing any
	// data. The later restore stage includes the writes and cannot prove this.
	f, err := os.CreateTemp(filepath.Dir(c.path), "reserve")
	checkCost(t, err)
	checkCost(t, reserveIdleRestore(f, c.size))
	reserved := idleAllocated(t, f.Name())
	if reserved < c.size || idleStat(t, f.Name()).Size() != c.size {
		t.Fatal("restore did not reserve the logical bytes")
	}
	checkCost(t, f.Close())
	checkCost(t, os.Remove(f.Name()))

	// Observe the actual stages before rename. After the archive rename a
	// foreground writer must wait for the directory sync to release its claim.
	testswap.Swap(t, &idlePublicationBarrier, func(_ *os.File, published bool) {
		switch {
		case !published && c.archiving:
			c.compressed = idleAllocated(t, idleStagePath(c.path))
		case !published:
			c.restored = idleAllocated(t, restoreStagePath(c.path))
		case c.archiving:
			c.contender, err = openTranscriptAppendFile(c.path)
			checkCost(t, err)
			c.blocked = time.Now()
			if !errors.Is(shareTranscript(c.contender, true), syscall.EWOULDBLOCK) {
				t.Fatal("writer did not encounter the publication lock")
			}
		}
	})
	runtime.GC()
	baseHeap, baseFD := idleHeap(), idleDescriptors(t)
	var delta []time.Duration
	for i := range pairs {
		// Alternate which side pays any first-use effects. Subtract within
		// each pair before sorting, never subtract the two percentiles.
		c.trial(t, i%2 == 0)
		c.trial(t, i%2 != 0)
		delta = append(delta, c.cold.first[i]-c.plain.first[i])
		if growth := idleDescriptors(t) - baseFD; growth != 0 {
			t.Fatalf("pair %d: descriptor growth %+d", i+1, growth)
		}
	}
	runtime.GC()
	retained := idleHeap() - baseHeap
	p95 := func(ds []time.Duration) time.Duration {
		slices.Sort(ds)
		return ds[(95*len(ds)-1)/100]
	}
	added, worst := p95(delta), slices.Max(delta)
	withinLatency := added <= 500*time.Millisecond && worst <= time.Second
	t.Logf("verified_pairs=%d logical_B=%d frames=%d first_p95_plain/cold=%v/%v added_p95=%v worst=%v enough_pairs=%t latency_within_limits=%t",
		pairs, c.size, c.frames, p95(c.plain.first), p95(c.cold.first), added, worst, pairs >= 30, withinLatency)
	t.Logf("p95_plain/cold hot_sync=%v/%v open_range=%v/%v cached_range=%v/%v publish=%v writer_wait=%v",
		p95(c.plain.hot), p95(c.cold.hot), p95(c.plain.ranges), p95(c.cold.ranges), p95(c.plain.cached), p95(c.cold.cached), p95(c.publish), p95(c.wait))
	t.Logf("bytes plain=%d archive_stage=%d restore_stage=%d reserved=%d peak_pinned=%d sampled_worker_heap_delta=%d within_128MiB=%t post_gc_heap_delta=%+d fd_delta=0",
		c.original, c.peakArchive, c.peakRestore, reserved, c.peakDisk, c.peakHeap, c.peakHeap <= 128<<20, retained)
	if pairs >= 30 && (!withinLatency || c.peakHeap > 128<<20) {
		t.Fatal("archive cost exceeds the release budget")
	}
}

func idleDescriptors(t *testing.T) int {
	fds, err := os.ReadDir("/dev/fd")
	checkCost(t, err)
	return len(fds)
}

func idleAllocated(t *testing.T, path string) int64 {
	return idleStat(t, path).Sys().(*syscall.Stat_t).Blocks * 512
}

func idleHeap() int64 {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64())
}

func (c *idleCost) archive(t *testing.T) {
	// Sample Go heap only during ArchiveIdle, outside foreground timings.
	// This is a sampled high-water mark, not a process RSS bound.
	runtime.GC()
	base := idleHeap()
	stop, peak := make(chan struct{}), make(chan int64)
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		var high int64
		for {
			high = max(high, idleHeap()-base)
			select {
			case <-tick.C:
			case <-stop:
				peak <- max(high, idleHeap()-base)
				return
			}
		}
	}()
	defer func() {
		close(stop)
		c.peakHeap = max(c.peakHeap, <-peak)
	}()
	c.archiving = true
	changed, err := new(IdleBatch).ArchiveIdle(t.Context(), c.path, c.session, time.Now().Add(-time.Hour), func(publish func() error) error {
		start := time.Now()
		err := publish()
		c.publish = append(c.publish, time.Since(start))
		return err
	})
	c.archiving = false
	checkCost(t, err)
	if !changed || c.contender == nil {
		t.Fatal("need an eligible history with a smaller archived allocation")
	}
	checkCost(t, shareTranscript(c.contender, true))
	c.wait = append(c.wait, time.Since(c.blocked))
	checkCost(t, c.contender.Close())
	c.contender = nil
}

func (c *idleCost) trial(t *testing.T, cold bool) {
	f, err := os.OpenFile(c.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	checkCost(t, err)
	_, err = io.CopyN(f, io.NewSectionReader(c.src, 0, c.size), c.size)
	checkCost(t, err)
	checkCost(t, f.Sync())
	checkCost(t, f.Close())
	ageIdleFile(t, c.path)
	side := &c.plain
	var old History
	if cold {
		side = &c.cold
		old, err = OpenHistory(c.path)
		checkCost(t, err)
		c.original = idleAllocated(t, c.path)
		c.archive(t)
	}
	// Cold means a fresh reader and decoder, not a flushed OS page cache.
	size := min(4096, c.size)
	off := min(c.size/2, archiveFrameSize) - size/2
	want, got := make([]byte, size), make([]byte, size)
	_, err = c.src.ReadAt(want, off)
	checkCost(t, err)
	start := time.Now()
	pinned, err := OpenHistory(c.path)
	checkCost(t, err)
	_, err = pinned.ReadAt(got, off)
	side.ranges = append(side.ranges, time.Since(start))
	checkCost(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal("range mismatch")
	}
	// The last half of the range remains in the reader's single-frame cache.
	for range 4 {
		clear(got)
		start = time.Now()
		_, err = pinned.ReadAt(got[size/2:], off+size/2)
		side.cached = append(side.cached, time.Since(start))
		checkCost(t, err)
		if !bytes.Equal(got[size/2:], want[size/2:]) {
			t.Fatal("cached range mismatch")
		}
	}
	a, ok := pinned.(*archivedHistory)
	if ok != cold {
		t.Fatalf("expected archived=%t before reopen", cold)
	}
	suffix := c.append(t, side)
	if cold {
		// Both retired generations are still pinned during restoration.
		c.peakArchive = max(c.peakArchive, c.compressed)
		c.peakRestore = max(c.peakRestore, c.restored)
		c.peakDisk = max(c.peakDisk, c.original+c.compressed+max(c.restored, idleAllocated(t, c.path)))
		c.verify(t, old, "")
		c.verify(t, pinned, "")
		src, _, _ := a.Outer()
		reader := src.(*archiveReader)
		c.frames = len(reader.frames)
		if archiveFrameSize != 4<<20 || int64(c.frames) != (c.size+archiveFrameSize-1)/archiveFrameSize || reader.decoder != nil || reader.block != nil || reader.compressed != nil {
			t.Fatal("frame bound or decoder release failed")
		}
	} else {
		c.verify(t, pinned, suffix)
	}
	current, err := OpenHistory(c.path)
	checkCost(t, err)
	if _, ok := current.(*os.File); !ok {
		t.Fatal("reopened append generation is not plain")
	}
	c.verify(t, current, suffix)
	checkCost(t, os.Remove(c.path))
}

func (c *idleCost) append(t *testing.T, side *idleTimings) string {
	turn := schema.Turn{Kind: schema.TurnUserInput, Timestamp: time.Unix(1800000000, 0).UTC(), Message: llm.User("Run the checks again.")}
	var suffix strings.Builder
	runtime.GC()
	start := time.Now()
	w, _, err := OpenWriterForSession(c.path, c.session)
	checkCost(t, err)
	defer w.Close()
	for i := range 5 {
		if i != 0 {
			start = time.Now()
		}
		r, err := w.Record(turn, RecordOptions{Door: DoorSynced})
		elapsed := time.Since(start)
		checkCost(t, err)
		if !r.Recorded || r.Seq != c.next+i || r.Offset != c.size+int64(suffix.Len()) {
			t.Fatal("unexpected durable append sequence or position")
		}
		suffix.WriteString(corpusLine(t, c.next+i, turn))
		if i == 0 {
			side.first = append(side.first, elapsed)
		} else {
			side.hot = append(side.hot, elapsed)
		}
	}
	checkCost(t, w.Close())
	return suffix.String()
}

func (c *idleCost) verify(t *testing.T, hst History, suffix string) {
	h := sha256.New()
	_, err := io.CopyN(h, hst, c.size)
	checkCost(t, err)
	tail, err := io.ReadAll(hst)
	checkCost(t, err)
	checkCost(t, hst.Close())
	if !bytes.Equal(h.Sum(nil), c.digest) || string(tail) != suffix {
		t.Fatal("logical prefix digest or appended bytes mismatch")
	}
}
