package tool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"io"
	"strconv"
	"strings"
	"sync"

	"primeradiant.com/evener/internal/shorthash"
)

// maxFailureLedgerEntries bounds the ledger's memory. It has room for
// successful signatures too, not just failing ones: a success keeps its entry
// (the body hash must survive to catch repetition), so every distinct
// signature a session dispatches accumulates.
const maxFailureLedgerEntries = 512

// maxFailureSnippets caps how many failure outputs are retained per
// signature, enough to show the parked-call intervention its evidence
// without accumulating unbounded text.
const maxFailureSnippets = 2

// maxFailureSnippetRunes truncates each retained failure output, in runes.
const maxFailureSnippetRunes = 500

// failureEntry tracks two independent streaks: consecutive failures sharing an
// error class, and consecutive calls returning a byte-identical result body.
// The semantic store keeps the failure streak, keyed by failureFingerprint;
// byte-identical calls share that fingerprint too, so their failure history
// lives there. The exact-call store keeps only the byte-identical repetition
// streak (bodyHash/bodyCount), the fast path that detects a call repeating the
// same result regardless of error status.
type failureEntry struct {
	class    string
	count    int
	snippets []string

	bodyHash  repetitionHash
	bodyCount int
}

// repetitionHash is the byte-identical-repetition fingerprint of one tool
// result body.
//
// It is a hash/maphash value rather than a truncated SHA-256 because of what the
// fingerprint is FOR: it answers "is this the same result body the model already
// returned", so the ledger can nudge and then park a model repeating itself. It
// is never a commitment, never leaves the process, and nothing verifies it. A
// per-process random seed makes a collision something the model cannot engineer;
// against a deterministic truncated SHA-256 a model could in principle craft a
// 64-bit prefix collision (about 2^32 work) and suppress its own repetition
// nudge. It is also far cheaper: no SHA-256 compression over a multi-megabyte
// tool result.
//
// The type exists so this value cannot be confused with the semantic dispatch
// fingerprints, which stay SHA-256 (breaker.go's dispatchKey) and are compared
// against the durable transcript.
type repetitionHash uint64

// repetitionSeed seeds every repetition fingerprint in this process. It is made
// once, at first use, because two fingerprints are only comparable when they
// share a seed: a fresh seed per call would make every body look distinct and
// the repetition nudge would never fire. maphash.Hash values are not copied
// after use, so each call builds its own and only the seed is shared.
var repetitionSeed = maphash.MakeSeed()

// hashResultBody returns the repetition fingerprint of one tool result body. It
// streams the body through the hash without copying it: a multi-megabyte result
// pays no body-sized allocation here.
func hashResultBody(body string) repetitionHash {
	var h maphash.Hash
	h.SetSeed(repetitionSeed)
	_, _ = h.WriteString(body) // maphash.Hash.WriteString never returns an error
	return repetitionHash(h.Sum64())
}

// failureLedger records consecutive identical-failure streaks per dispatch
// fingerprint so the breaker can nudge and then park runaway tool calls. It is
// one-per-session (owned by a *Registry) and safe for concurrent use, since
// tool batches can dispatch in parallel.
type failureLedger struct {
	mu sync.Mutex
	// entries is keyed by exactSignature, preserving the original exact-call
	// fast path: byte-identical calls share an entry, so the body-hash
	// repetition streak behaves as it always did. It carries NO failure streak:
	// that lives on the semantic fingerprint, which byte-identical calls share,
	// so maintaining one here would be bookkeeping nothing reads.
	entries map[string]*failureEntry
	order   []string // entries LRU, most-recently-used last

	// semantic is keyed by failureFingerprint: calls that differ only in
	// free-text or neutral/default arguments share a failure run here, so a
	// semantic loop is caught even though its exact bytes keep changing. It
	// carries its own bounded history so a fingerprint's run never evicts
	// another's, and it is deliberately separate from entries so the exact-call
	// repetition fast path is untouched.
	semantic      map[string]*failureEntry
	semanticOrder []string // semantic LRU, most-recently-used last
}

func newFailureLedger() *failureLedger {
	return &failureLedger{
		entries:  make(map[string]*failureEntry),
		semantic: make(map[string]*failureEntry),
	}
}

// exactSignature returns the ledger key for a dispatch under the exact-call
// fast path: the tool name plus a hash of its raw argument bytes. Two calls
// with byte-identical arguments share a signature. It is also the fallback
// fingerprint for arguments that cannot be canonicalized, so a malformed call
// still gets exact-call detection.
func exactSignature(name string, args []byte) string {
	return name + ":" + shorthash.Sum(args)
}

// parsedArguments is one parse of a tool call's argument body. The semantic
// fingerprint and dispatch both read this value, so a call's JSON is decoded a
// single time per dispatch rather than once per consumer.
type parsedArguments struct {
	value any
	ok    bool
}

// parseArguments decodes raw as the single well-formed JSON value a tool call
// carries, keeping numbers as json.Number so the fingerprint can fold them
// exactly. ok is false for a body that is not one JSON value or exceeds the
// argument bound; the fingerprint then falls back to the exact signature and
// dispatch rejects the body through the tool's own decoder.
func parseArguments(raw []byte) parsedArguments {
	if err := ValidateRawArguments(raw); err != nil {
		return parsedArguments{}
	}
	if len(raw) == 0 {
		return parsedArguments{ok: true}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return parsedArguments{}
	}
	// Reject trailing tokens: only one JSON value is a valid call body.
	if _, err := dec.Token(); err != io.EOF {
		return parsedArguments{}
	}
	return parsedArguments{value: v, ok: true}
}

// dispatchKey holds the two ledger keys one dispatch is judged under. Both are
// derived from the call's name and raw argument bytes, and both are computed
// once per dispatch by newDispatchKey so the semantic canonicalization (walk,
// re-encode) is paid at most once even though check, record, and
// clearFailures each need the keys.
type dispatchKey struct {
	exact    string
	semantic string
}

// newDispatchKey computes both ledger keys for a single dispatch. It is the
// only production caller of exactSignature and failureFingerprint, so a tool
// call's arguments are hashed exactly once on the dispatch path regardless of
// how many ledger operations consult the result. parsed is the call's single
// decode; normalize is the tool's RegisteredTool.NormalizeArgs, or nil when the
// tool has none or is unknown.
func newDispatchKey(name string, args []byte, parsed parsedArguments, normalize func(map[string]any) (map[string]any, error)) dispatchKey {
	return dispatchKey{
		exact:    exactSignature(name, args),
		semantic: failureFingerprint(name, args, parsed, normalize),
	}
}

// failureFingerprint returns the ledger key for a dispatch's repeated-failure
// run. Unlike exactSignature it hashes a normalized view of the arguments:
// free-text fields no tool executes on (intent, and the shell tool's
// presentation-only job description) are dropped and JSON key order and
// whitespace are canonicalized. A call that changes only those is the same
// failing operation, while any change to a field the tool executes on (target
// ref, mode, offset, regex, or a presence-sensitive default such as
// offset_bytes=0) keeps its own fingerprint and bounded history: values are
// never judged to be "defaults" by their content alone. The exception is the
// tool's own normalize (its NormalizeArgs): what dispatch removes before the
// handler runs is, by that tool's contract, the same call as leaving it out.
//
// Arguments that are not a single well-formed JSON value fall back to
// exactSignature, preserving the original byte-exact behavior.
func failureFingerprint(name string, args []byte, parsed parsedArguments, normalize func(map[string]any) (map[string]any, error)) string {
	canonical, ok := canonicalArgumentBytes(name, parsed, normalize)
	if !ok {
		return exactSignature(name, args)
	}
	return name + ":sem:" + shorthash.Sum(canonical)
}

// canonicalArgumentBytes returns the canonical byte view of a tool call's
// arguments used by the semantic failure fingerprint. parsed carries the
// call's single decode; the bool is false when that decode does not hold one
// well-formed JSON value, in which case the caller must fall back to the exact
// signature.
func canonicalArgumentBytes(name string, parsed parsedArguments, normalize func(map[string]any) (map[string]any, error)) ([]byte, bool) {
	// A body that is not one well-formed JSON value was never decoded, so it
	// falls back to the exact signature: opaque bytes, which is both cheaper
	// and what dispatch will do with it.
	if !parsed.ok {
		return nil, false
	}
	v := parsed.value
	// A root null body decodes to a nil value, but the dispatch path treats it
	// exactly like an empty argument object (registry.executeCall normalizes a
	// nil args map to map[string]any{}). Canonicalize it to the same bytes as a
	// zero-length body so both dispatch to the same effective call. Only the
	// root value is folded: a null nested in an object or array reaches the
	// handler as a real value and keeps its own canonical form.
	if v == nil {
		return []byte("{}"), true
	}
	canonical := canonicalizeValue(v, true, name == "shell")
	// Apply the tool's own normalizer after canonicalizeValue, so it sees
	// numbers already folded to int64 or float64 as dispatch's decoder gives
	// them. A normalizer error means dispatch rejects the call, so the
	// un-normalized view still names it.
	if object, isObject := canonical.(map[string]any); isObject && normalize != nil {
		if normalized, err := normalize(object); err == nil {
			canonical = normalized
		}
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

// canonicalizeValue recursively prunes fields that no tool executes on from a
// decoded JSON value. Maps are re-encoded by json.Marshal with sorted keys, so
// key order and whitespace cannot change the fingerprint.
//
// Fields are dropped by NAME only, and only at the top-level argument object:
// the registry strips just the top-level `intent`, so a nested `intent` is
// passed to the handler and must stay part of the fingerprint. A value that
// looks like a default is
// deliberately kept, because whether a value means "omitted" is a property of
// the field's contract, not of the value: a present read_transcript
// offset_bytes=0 selects the retained-page operation while omitting it selects
// the default view, and a present task_list depends_on: [0] clears a task's
// dependencies while omitting it leaves them alone. Pruning by value folded
// those meaningful calls into the omitted form and could park a call the model
// legitimately changed. The cost of not pruning is only that a caller which
// materializes a real default gets its own fingerprint, which delays the
// breaker rather than refusing a call that was meant to change.
func canonicalizeValue(v any, topLevel, dropDescription bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if topLevel && k == "intent" {
				continue // free text; the registry strips the top-level one
			}
			if topLevel && dropDescription && k == "description" {
				continue // the shell tool's job label, presentation only
			}
			out[k] = canonicalizeValue(val, false, false)
		}
		return out
	case []any:
		out := make([]any, 0, len(x))
		for _, item := range x {
			out = append(out, canonicalizeValue(item, false, false))
		}
		return out
	case json.Number:
		return canonicalNumber(x)
	default:
		return v
	}
}

// canonicalNumber folds a JSON number into a canonical Go representation so
// equivalent literals share a fingerprint: within int64, "1", "1.0" and "1e0"
// all fold, and an integer token that overflows int64 is kept as its exact
// json.Number text rather than rounded through float64. ParseFloat is lossy
// above 2^53, so rounding would let two distinct integers collapse to the same
// float and therefore the same fingerprint, giving two different failing calls
// one shared failure run. json.Number marshals as its raw literal, so the value
// stays exact and distinct. The ParseInt path runs first, so every value that
// fits int64 keeps its exact folded form, and the float path still serves
// literals that are not integer-shaped.
//
// KNOWN LIMITATION. Only a BARE integer token overflows exactly. Suffixed
// spellings of an integer beyond int64 -- "9223372036854775808.0",
// "9223372036854775808e0" -- are not integer-shaped, so they still round
// through ParseFloat. That has two narrow consequences of opposite severity.
// A suffixed spelling does not fold with the bare form of the same number,
// which is the safe direction: the breaker fires later than it otherwise
// would. But two distinct integers beyond int64 written with the same suffix
// still collapse to one fingerprint, which is the HARMFUL direction -- the same
// collision class this fix closes for bare tokens, just narrower, because a
// genuinely changed call is then treated as a repeat and parked rather than
// executed. Folding them exactly needs arbitrary-precision parsing,
// which is deliberately NOT done here: big.Rat materializes a token's exponent
// before it can ask whether the value is an integer, so an eleven-byte
// "1e1000000" expands to a million digits (measured: ~19ms and ~3MB against
// ~3us through ParseFloat). This runs before argument validation on
// model-supplied input, so that expansion is a CPU and memory amplification.
// Do not reintroduce it without bounding the exponent first.
func canonicalNumber(n json.Number) any {
	s := n.String()
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	if isIntegerLiteral(s) {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return n
}

// isIntegerLiteral reports whether s is an integer-shaped JSON number token: an
// optional leading sign followed by one or more decimal digits and nothing
// else. Such a token denotes an exact integer that may exceed int64, so it must
// not be rounded through float64.
func isIntegerLiteral(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '+' || s[0] == '-' {
		i++
	}
	if i == len(s) {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// breakerThreshold is how many times a signature may produce the same answer
// before the breaker intervenes. The second such result carries a nudge. For
// repeated failures by a tool that can change state, the call that would be
// the third is not executed at all. Repeated identical successes only ever
// draw the nudge, since the next one may be the call that finally sees a
// changed world. Read-only failures follow the same rule as successes: the
// state they read may have changed, so their repeats always dispatch.
const breakerThreshold = 2

// ParkPrefix begins the body of every call Evener refuses without executing;
// layers that count refusals match on it.
const ParkPrefix = "evener did not execute this call: "

// The intervention texts. Parked results all begin with parkPrefix, which is
// the stable marker other layers count them by.
//
// The failure nudge stays a fixed string: the park check refuses a mutating
// call once its failure streak reaches breakerThreshold, so record() only
// observes a streak above that threshold for read-only calls, which are never
// parked and keep receiving the fixed nudge.
const (
	parkPrefix       = ParkPrefix
	failureNudgeText = "You just ran the same tool twice with the same arguments and got the same failure. Consider an alternate approach"
)

// repetitionNudgePrefix is the fixed front of every repetition nudge (the count
// follows it); IsBreakerNudge matches on it, so a reworded nudge cannot silently
// stop being recognized as one.
const repetitionNudgePrefix = "You have now made this same call and received the identical result "

// repetitionNudgeText builds the nudge for a run of consecutive identical
// results. Repetition is never parked, so count can climb arbitrarily high
// as a session loops; stating the real count lets a long loop read as
// escalating rather than repeating the same "twice" wording forever.
func repetitionNudgeText(count int, resultToolName string) string {
	if strings.TrimSpace(resultToolName) == "" {
		resultToolName = DefaultResultToolName
	}
	return fmt.Sprintf(repetitionNudgePrefix+"%d times in a row. Stop repeating. Wait: end your turn with %s (next=\"log_quietly_and_end_turn\") if a watch/wake covers wait; else job_watch: after_seconds (persistent), output_match (observable shell), or one-shot background shell progress_interval_ms then yield. One-shot timer: handoff via send_and_end_turn with timing/purpose/content, output if schema requires. Final: done/handoff.", count, resultToolName)
}

// IsBreakerNudge reports whether text is the breaker's intervention text —
// appendIntervention's failure or repetition nudge — rather than a note about a
// tool result. A search result lists entries, then its own notes after a blank
// line, and the registry appends the nudge the same way, so a reader that keeps
// the notes cannot tell them apart by position when the result wrote none. The
// compaction summarizer uses this to end a result's notes where the registry's
// intervention begins (#4223). Every text appendIntervention appends must match
// here, or a reader reads that intervention as a note again.
func IsBreakerNudge(text string) bool {
	text = strings.TrimSpace(text)
	return text == failureNudgeText || strings.HasPrefix(text, repetitionNudgePrefix)
}

// failureParkText is the body of a refused call whose signature keeps failing
// the same way. It shows the failures themselves so the model can see what it
// is being asked to stop repeating.
func failureParkText(name string, snippets []string) string {
	var b strings.Builder
	b.WriteString(parkPrefix)
	b.WriteString(name)
	b.WriteString(" with equivalent arguments has now failed 3 times with the same error; it will not be executed again until you change the arguments or the approach.")
	if len(snippets) > 0 {
		b.WriteString("\n\nThe failures so far:")
		for i, snippet := range snippets {
			fmt.Fprintf(&b, "\n%d. %s", i+1, snippet)
		}
	}
	return b.String()
}

// appendIntervention adds breaker text after the result body, separated by a
// blank line, on both the model-facing output and the full output, and records
// it on BreakerHint for structured callers.
func appendIntervention(res *ExecResult, text string) {
	res.Output += "\n\n" + text
	if res.FullOutput != "" {
		res.FullOutput += "\n\n" + text
	}
	res.BreakerHint = text
}

// breakerBypassKey marks a context whose dispatch the breaker must not judge.
type breakerBypassKey struct{}

// WithBreakerBypass exempts calls made with the returned context from the
// repeated-call breaker. It is for re-dispatches a human explicitly
// authorized, where refusing the call would override that decision.
func WithBreakerBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, breakerBypassKey{}, true)
}

func breakerBypassed(ctx context.Context) bool {
	bypass, _ := ctx.Value(breakerBypassKey{}).(bool)
	return bypass
}

// check is the pre-dispatch read: the normalized fingerprint's current
// consecutive-failure streak and recorded failure snippets, plus the exact
// call's consecutive-identical-body streak, without mutating the ledger.
func (l *failureLedger) check(key dispatchKey) (failStreak int, repeatStreak int, snippets []string) {
	if l == nil { // a zero-value Registry has no ledger and judges nothing
		return 0, 0, nil
	}
	// The key is computed by the caller before dispatch, off l.mu: the semantic
	// fingerprint canonicalizes a large call body, and doing that under the lock
	// would stall every other dispatch in the batch.
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.semantic[key.semantic]; ok {
		failStreak = e.count
		snippets = append([]string(nil), e.snippets...)
	}
	if e, ok := l.entries[key.exact]; ok {
		repeatStreak = e.bodyCount
	}
	return failStreak, repeatStreak, snippets
}

// record is the post-dispatch write for both triggers. The body-hash streak
// tracks byte-identical result bodies regardless of error status: repetition
// itself is the signal, since a tool's error flag cannot be trusted (a
// failing call can report isErr=false with the failure as plain body text).
// It is tracked on the exact call, so the repetition nudge is unchanged. The
// returned failure streak is the semantic fingerprint's run; byte-identical
// calls share that fingerprint, so the exact entry need not maintain a failure
// streak of its own. A success zeroes the semantic failure streak and clears
// its class and snippets, but the entry survives so the body hash persists.
func (l *failureLedger) record(key dispatchKey, isErr bool, output string) (failStreak int, repeatStreak int) {
	if l == nil { // a zero-value Registry has no ledger and judges nothing
		return 0, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	e, ok := l.entries[key.exact]
	if !ok {
		e = &failureEntry{}
		l.entries[key.exact] = e
	}
	l.order = l.touch(l.order, l.entries, key.exact)

	bodyHash := hashResultBody(output)
	if e.bodyHash == bodyHash {
		e.bodyCount++
	} else {
		e.bodyHash = bodyHash
		e.bodyCount = 1
	}
	repeatStreak = e.bodyCount

	s, ok := l.semantic[key.semantic]
	if !ok {
		// A successful dispatch carries no failure evidence worth remembering.
		// Creating a semantic entry for it would consume an LRU slot, so a
		// session issuing more than maxFailureLedgerEntries distinct successful
		// calls between two failures of one fingerprint would evict the pending
		// run and delay or skip the park the semantic breaker exists to apply.
		if !isErr {
			return 0, repeatStreak
		}
		s = &failureEntry{}
		l.semantic[key.semantic] = s
	}
	l.semanticOrder = l.touch(l.semanticOrder, l.semantic, key.semantic)
	failStreak = observeFailure(s, isErr, output)

	return failStreak, repeatStreak
}

// observeFailure advances an entry's consecutive-failure streak for one
// result, returning the new count (0 for a success). A failure of a different
// error class restarts the streak at 1 with that failure's snippet; matching
// failures extend it, keeping only the most recent maxFailureSnippets.
func observeFailure(e *failureEntry, isErr bool, output string) int {
	if !isErr {
		e.class = ""
		e.count = 0
		e.snippets = nil
		return 0
	}
	class := errorClass(output)
	snippet := TruncateRunes(output, maxFailureSnippetRunes)

	if e.class != class {
		e.class = class
		e.count = 1
		e.snippets = []string{snippet}
		return 1
	}

	e.count++
	if len(e.snippets) >= maxFailureSnippets {
		e.snippets = e.snippets[1:]
	}
	e.snippets = append(e.snippets, snippet)
	return e.count
}

// clearFailures retires a call's failure evidence — the semantic fingerprint's
// run: its streak, error class, and retained snippets. A human who authorizes a
// dispatch has judged the refusals that preceded it, so they may no longer park
// a later equivalent call; if the authorized call fails again, the next
// ordinary one records a fresh streak of 1.
//
// The exact-call entry has no failure streak to retire: it keeps only the
// byte-identical repetition tracking. It is still touched here so it stays
// recently used.
//
// The body-hash streak is deliberately left alone. Repetition only ever nudges,
// and approving a call says nothing about whether its output changed.
func (l *failureLedger) clearFailures(key dispatchKey) {
	if l == nil { // a zero-value Registry has no ledger and judges nothing
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.semantic[key.semantic]; ok {
		e.class = ""
		e.count = 0
		e.snippets = nil
		l.semanticOrder = l.touch(l.semanticOrder, l.semantic, key.semantic)
	}
	if _, ok := l.entries[key.exact]; ok {
		l.order = l.touch(l.order, l.entries, key.exact)
	}
}

// touch moves key to the most-recently-used end of order and evicts the
// least-recently-used key from entries if the store has grown past its bound.
// Recency, not age since first sight, decides what survives: a key that keeps
// recurring is exactly the one the breaker must not forget, however much
// unrelated one-off traffic flows around it. Must be called with l.mu held.
func (l *failureLedger) touch(order []string, entries map[string]*failureEntry, key string) []string {
	for i, k := range order {
		if k == key {
			order = append(order[:i], order[i+1:]...)
			break
		}
	}
	order = append(order, key)
	if len(order) <= maxFailureLedgerEntries {
		return order
	}
	oldest := order[0]
	order = order[1:]
	delete(entries, oldest)
	return order
}

// errorClass normalizes a tool error output into a stable 8-character
// digest so that transient details (timings, job IDs) don't defeat
// streak detection across otherwise-identical failures.
func errorClass(output string) string {
	line := firstNonBlankLine(output)
	line = strings.Join(strings.Fields(line), " ")
	line = strings.ToLower(line)
	line = replaceDigitRuns(line, "#")
	line = TruncateRunes(line, 200)

	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:4])
}

func firstNonBlankLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			return line
		}
	}
	return ""
}

func replaceDigitRuns(s, replacement string) string {
	var b strings.Builder
	inDigits := false
	for _, r := range s {
		if r >= '0' && r <= '9' {
			if !inDigits {
				b.WriteString(replacement)
				inDigits = true
			}
			continue
		}
		inDigits = false
		b.WriteRune(r)
	}
	return b.String()
}

// TruncateRunes cuts s to at most maxRunes runes, never splitting a multi-byte
// rune. Exported so the agent package's steering messages truncate the same
// way tool results do.
func TruncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
