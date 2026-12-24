package transcript

import (
	"sync"
	"sync/atomic"
)

// A resume scan decodes every recorded entry before the daemon that owns the
// transcript can announce itself, and that decode is pure CPU over lines that
// do not depend on each other. On a 510 MB / 38,371-entry transcript it is 85%
// of `evener serve --resume`'s startup: 9.15s of 10.75s sampled inside
// scanForResume's DecodeEntry call, of which 7.20s is the strict decode and
// 1.43s the record-boundary peek. The scan therefore hands its entry lines to a
// bounded pool of decode workers and keeps file order and the first file-order
// error itself, so none of the sequential scan's guarantees move.

// resumeDecodeMaxWorkers caps the decode pool. The decode is memory-bandwidth
// bound well before a wide host's core count, and each worker holds one batch
// of raw entry lines, so this cap bounds what the pool costs the rest of the
// process.
const resumeDecodeMaxWorkers = 16

// resumeDecodeInFlightBytes bounds the raw entry lines the scan holds for
// decode at once, so a pool of resumeDecodeMaxWorkers cannot hold that many
// maximum-size records. A single line larger than the whole budget is admitted
// once the budget is otherwise empty (see resumeDecodeBudget.acquire), because
// DefaultMaxLineBytes places no limit on one record.
const resumeDecodeInFlightBytes = 64 << 20

// resumeDecodeBatchBytes is how many bytes of entry lines the scan gathers
// before it hands them to a worker. Most entries are a few kilobytes and decode
// faster than a goroutine wakes, so a handoff per line costs more than the
// decode it buys.
const resumeDecodeBatchBytes = 256 << 10

// resumeDecodeSeam, when non-nil, is told each time a worker enters (true) and
// leaves (false) the decode of one line. Test seam only, nil in production: it
// is what pins that the scan's decode really is concurrent, and that the scan
// joins its workers before it returns.
var resumeDecodeSeam func(entering bool)

// resumeDecoderGoroutines counts the decode-pool goroutines running now: one
// per worker plus the collector. startResumeDecoderGoroutine and its deferred
// counterpart bracket each one, so a non-zero count after finish returns means
// a pool nobody joined. Tests read it; nothing else does.
var resumeDecoderGoroutines atomic.Int64

func startResumeDecoderGoroutine() { resumeDecoderGoroutines.Add(1) }
func stopResumeDecoderGoroutine()  { resumeDecoderGoroutines.Add(-1) }

// resumeDecodeWorkerCount is how many decode workers a scan runs on a process
// with gomaxprocs usable cores.
func resumeDecodeWorkerCount(gomaxprocs int) int {
	if gomaxprocs < 1 {
		gomaxprocs = 1
	}
	return min(gomaxprocs, resumeDecodeMaxWorkers)
}

// resumeDecodeBudget charges raw entry-line bytes until their decode finishes.
// limit is the byte count that may be held at once: production sets it from
// resumeDecodeInFlightBytes, and a test sets a small one on a budget it built
// so the blocking path can be reached without 64 MiB of queued lines.
type resumeDecodeBudget struct {
	mu    sync.Mutex
	cond  *sync.Cond
	used  int64
	limit int64
}

func newResumeDecodeBudget() *resumeDecodeBudget {
	b := &resumeDecodeBudget{limit: resumeDecodeInFlightBytes}
	b.cond = sync.NewCond(&b.mu)
	return b
}

// acquire charges n bytes, waiting while the budget is full. A line that alone
// exceeds the budget is admitted once the budget is otherwise empty, so one
// maximum-size record always proceeds instead of deadlocking the scan.
func (b *resumeDecodeBudget) acquire(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.used > 0 && b.used+n > b.limit {
		b.cond.Wait()
	}
	b.used += n
}

func (b *resumeDecodeBudget) release(n int64) {
	b.mu.Lock()
	b.used -= n
	b.cond.Broadcast()
	b.mu.Unlock()
}

// resumeDecodeBatch is a run of consecutive entry lines handed to a worker.
// index is the batch's own place in file order, and size its lines' bytes.
type resumeDecodeBatch struct {
	index int
	size  int64
	lines [][]byte
}

// resumeDecodeResult is one decoded batch: its entries in file order and the
// first error among them.
type resumeDecodeResult struct {
	index   int
	entries []Entry
	err     error
}

// resumeDecoder decodes a resume scan's entry lines on a bounded pool of
// workers. The scanner submits lines in file order and finish returns the
// entries in that order with the first file-order error; neither property
// depends on which worker finished first, and no worker outlives finish.
type resumeDecoder struct {
	jobs      chan resumeDecodeBatch
	results   chan resumeDecodeResult
	budget    *resumeDecodeBudget
	workers   sync.WaitGroup
	collected chan struct{}
	closed    sync.Once

	// entries and firstErr belong to the collector alone. finish reads them
	// after collected is closed, which orders that read after every write.
	entries  []Entry
	firstErr error

	// supersede, when set, is given each entry a later compaction replaced,
	// and superseded counts the entries it has been given.
	supersede  func(*Entry)
	superseded int

	// batch is the run being gathered. It is the submitting scanner's alone.
	batch resumeDecodeBatch
}

func newResumeDecoder(workers int, supersede func(*Entry)) *resumeDecoder {
	if workers < 1 {
		workers = 1
	}
	d := &resumeDecoder{
		jobs:    make(chan resumeDecodeBatch, workers),
		results: make(chan resumeDecodeResult, workers),
		budget:  newResumeDecodeBudget(),
		// entries is non-nil even for a header-only transcript: the
		// delegate-attention fold keys on nilness to decide whether it can fold
		// in memory or must re-read the file.
		entries:   make([]Entry, 0),
		collected: make(chan struct{}),
		supersede: supersede,
	}
	d.workers.Add(workers)
	for range workers {
		go d.work()
	}
	go d.collect()
	return d
}

// submit adds line, the next entry line in file order, to the batch being
// gathered and hands a full batch to a worker. Only a handed-over batch is
// charged to the budget, so the one being gathered never reaches the size of a
// batch. The caller must not touch line afterwards.
func (d *resumeDecoder) submit(line []byte) {
	if d.batch.size+int64(len(line)) > resumeDecodeBatchBytes {
		d.flush()
	}
	d.batch.lines = append(d.batch.lines, line)
	d.batch.size += int64(len(line))
	if d.batch.size >= resumeDecodeBatchBytes {
		d.flush()
	}
}

func (d *resumeDecoder) flush() {
	if len(d.batch.lines) == 0 {
		return
	}
	d.budget.acquire(d.batch.size)
	d.jobs <- d.batch
	d.batch = resumeDecodeBatch{index: d.batch.index + 1}
}

// finish closes the pool, waits for every worker and the collector, and
// returns the decoded entries in file order with the first file-order error.
// It is safe to call only after the last submit.
func (d *resumeDecoder) finish() ([]Entry, error) {
	d.closed.Do(func() {
		d.flush()
		close(d.jobs)
		d.workers.Wait()
		close(d.results)
		<-d.collected
	})
	return d.entries, d.firstErr
}

func (d *resumeDecoder) work() {
	startResumeDecoderGoroutine()
	defer stopResumeDecoderGoroutine()
	defer d.workers.Done()
	for batch := range d.jobs {
		result := resumeDecodeResult{index: batch.index, entries: make([]Entry, len(batch.lines))}
		for i, line := range batch.lines {
			var err error
			result.entries[i], err = decodeResumeLine(line)
			if err != nil && result.err == nil {
				result.err = err
			}
			// The raw line is free once it is decoded, whatever the decode said.
			batch.lines[i] = nil
		}
		d.budget.release(batch.size)
		d.results <- result
	}
}

// decodeResumeLine uses decodeEntryOnePass, not DecodeEntry: one strict parse
// per record instead of DecodeEntry's boundary parse plus the whole-entry
// decode.
func decodeResumeLine(line []byte) (Entry, error) {
	if resumeDecodeSeam != nil {
		resumeDecodeSeam(true)
		defer resumeDecodeSeam(false)
	}
	return decodeEntryOnePass(line)
}

// collect applies results in file order. pending holds the results that
// arrived before their predecessor; it holds entries the scan's own slice
// would hold anyway, and only as many as were submitted.
func (d *resumeDecoder) collect() {
	startResumeDecoderGoroutine()
	defer stopResumeDecoderGoroutine()
	defer close(d.collected)
	pending := make(map[int]resumeDecodeResult)
	next := 0
	for res := range d.results {
		pending[res.index] = res
		for {
			ready, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			for _, entry := range ready.entries {
				if d.supersede != nil && entry.Turn.Kind.IsCompaction() {
					for ; d.superseded < len(d.entries); d.superseded++ {
						d.supersede(&d.entries[d.superseded])
					}
				}
				d.entries = append(d.entries, entry)
			}
			if d.firstErr == nil {
				d.firstErr = ready.err
			}
			next++
		}
	}
}
