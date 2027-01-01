package delegatestore

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/aliascheck"
)

// The EventKind enum and Event's payload fields must agree one-to-one: a
// payload field whose JSON name is x belongs to kind "delegate_x". The
// production table is the only place that pairs them, so it cannot be its own
// oracle. The helpers below derive the pairing from the package's EventKind
// declarations and Event's struct tags instead, independently of
// eventKindSpecs.

// eventPayloadFields returns Event's payload fields, in declaration order. A
// payload field is an Event field whose type is a pointer; Kind, Seq, TS and
// DelegateID are the only non-payload fields. Filtering by pointer type (not
// by whether the derived kind is declared) is what keeps a new payload field
// with no kind visible to the completeness check.
func eventPayloadFields(tb testing.TB) []reflect.StructField {
	tb.Helper()
	eventType := reflect.TypeFor[Event]()
	var fields []reflect.StructField
	for field := range eventType.Fields() {
		if field.Type.Kind() != reflect.Pointer {
			continue
		}
		if jsonFieldName(field) == "" {
			tb.Fatalf("Event payload field %s has no JSON name", field.Name)
		}
		fields = append(fields, field)
	}
	if len(fields) == 0 {
		tb.Fatal("Event has no pointer payload fields")
	}
	return fields
}

func jsonFieldName(field reflect.StructField) string {
	name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	return name
}

// eventKindForField derives a payload field's kind from its JSON name. Callers
// pass fields from eventPayloadFields, which already rejects a field without a
// JSON name.
func eventKindForField(field reflect.StructField) EventKind {
	return EventKind("delegate_" + jsonFieldName(field))
}

func eventPayloadField(tb testing.TB, kind EventKind) (reflect.StructField, bool) {
	tb.Helper()
	for _, field := range eventPayloadFields(tb) {
		if eventKindForField(field) == kind {
			return field, true
		}
	}
	return reflect.StructField{}, false
}

// attachEventPayload attaches a fresh zero payload of field's type to event.
func attachEventPayload(tb testing.TB, event *Event, field reflect.StructField) reflect.Value {
	tb.Helper()
	return attachEventPayloadField(event, field)
}

// attachEventPayloadField is attachEventPayload without testing.TB. A fuzz
// target's callback may not call *testing.F methods, so it uses this directly.
func attachEventPayloadField(event *Event, field reflect.StructField) reflect.Value {
	payload := reflect.New(field.Type.Elem())
	reflect.ValueOf(event).Elem().FieldByIndex(field.Index).Set(payload)
	return payload
}

// declaredEventKinds collects every EventKind-typed string constant in the
// package's non-test sources. Scanning the whole package, not one named file,
// keeps a kind declared in a new event_*.go file visible.
func declaredEventKinds(tb testing.TB) []EventKind {
	tb.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		tb.Fatalf("read package directory: %v", err)
	}
	fileSet := token.NewFileSet()
	var kinds []EventKind
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, filepath.Join(".", name), nil, 0)
		if err != nil {
			tb.Fatalf("parse %s: %v", name, err)
		}
		kinds = append(kinds, eventKindConsts(tb, file)...)
	}
	slices.Sort(kinds)
	return kinds
}

func eventKindConsts(tb testing.TB, file *ast.File) []EventKind {
	tb.Helper()
	var kinds []EventKind
	for _, declaration := range file.Decls {
		genDecl, ok := declaration.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.CONST {
			continue
		}
		// A spec that omits its type inherits the previous spec's type, so a
		// kind added without repeating EventKind in the same const block is
		// still collected.
		inEventKindBlock := false
		for _, spec := range genDecl.Specs {
			valueSpec, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			switch {
			case isEventKindIdent(valueSpec.Type):
				inEventKindBlock = true
			case valueSpec.Type != nil:
				inEventKindBlock = false
				continue
			case !inEventKindBlock && !declaresEventKindByConversion(valueSpec):
				continue
			}
			for _, expression := range valueSpec.Values {
				if kind, ok := eventKindLiteral(tb, expression); ok {
					kinds = append(kinds, kind)
				}
			}
		}
	}
	return kinds
}

// eventKindLiteral reads an EventKind string literal, including the conversion
// spelling EventKind("delegate_x"). Any other value in an EventKind
// declaration is a form this scan cannot read, so it fails loudly rather than
// letting a kind escape the completeness check.
func eventKindLiteral(tb testing.TB, expression ast.Expr) (EventKind, bool) {
	tb.Helper()
	switch value := expression.(type) {
	case *ast.BasicLit:
		if value.Kind != token.STRING {
			tb.Fatalf("EventKind value %s is not a string literal", value.Value)
		}
		kind, err := strconv.Unquote(value.Value)
		if err != nil {
			tb.Fatalf("unquote EventKind literal %s: %v", value.Value, err)
		}
		return EventKind(kind), true
	case *ast.CallExpr:
		if !isEventKindIdent(value.Fun) || len(value.Args) != 1 {
			tb.Fatalf("EventKind value is not an EventKind(\"...\") conversion")
		}
		return eventKindLiteral(tb, value.Args[0])
	default:
		tb.Fatalf("EventKind value %T is not a string literal or EventKind conversion", expression)
		return "", false
	}
}

// declaresEventKindByConversion reports whether an untyped spec's value is the
// EventKind("...") spelling, which declares a kind outside a typed const block.
func declaresEventKindByConversion(spec *ast.ValueSpec) bool {
	for _, expression := range spec.Values {
		if call, ok := expression.(*ast.CallExpr); ok && isEventKindIdent(call.Fun) {
			return true
		}
	}
	return false
}

func isEventKindIdent(expression ast.Expr) bool {
	if parenthesized, ok := expression.(*ast.ParenExpr); ok {
		return isEventKindIdent(parenthesized.X)
	}
	ident, ok := expression.(*ast.Ident)
	return ok && ident.Name == "EventKind"
}

// TestEventKindTableComplete is the independent net under eventKindSpecs. It
// reads the EventKind declarations and Event's payload fields rather than the
// table, so a kind added with no row, a payload field added with no kind, a
// row bound to another kind's payload, or a row missing apply/clone handling
// fails here.
func TestEventKindTableComplete(t *testing.T) {
	t.Parallel()
	declared := declaredEventKinds(t)
	fields := eventPayloadFields(t)

	declaredSet := make(map[EventKind]bool, len(declared))
	for _, kind := range declared {
		if declaredSet[kind] {
			t.Errorf("the package declares EventKind %q more than once", kind)
		}
		declaredSet[kind] = true
	}
	fieldKinds := make(map[EventKind]bool, len(fields))
	for _, field := range fields {
		kind := eventKindForField(field)
		if fieldKinds[kind] {
			t.Errorf("Event has more than one payload field for kind %q", kind)
		}
		fieldKinds[kind] = true
	}
	for kind := range declaredSet {
		if !fieldKinds[kind] {
			t.Errorf("EventKind %q has no pointer payload field (want JSON name %q)", kind, strings.TrimPrefix(string(kind), "delegate_"))
		}
	}
	for kind := range fieldKinds {
		if !declaredSet[kind] {
			t.Errorf("Event payload field names kind %q, which the package does not declare", kind)
		}
	}

	rowCount := make(map[EventKind]int, len(eventKindSpecs))
	rowByKind := make(map[EventKind]eventKindSpec, len(eventKindSpecs))
	for _, spec := range eventKindSpecs {
		rowCount[spec.kind]++
		rowByKind[spec.kind] = spec
		if !declaredSet[spec.kind] {
			t.Errorf("eventKindSpecs has a row for undeclared kind %q", spec.kind)
		}
	}

	applyNames := make(map[string]EventKind, len(eventKindSpecs))
	for _, kind := range declared {
		if rowCount[kind] != 1 {
			t.Errorf("EventKind %q has %d eventKindSpecs rows, want 1", kind, rowCount[kind])
			continue
		}
		spec := rowByKind[kind]
		field, ok := eventPayloadField(t, kind)
		if !ok {
			continue
		}
		event := Event{Kind: kind, DelegateID: "dlg_1"}
		if spec.present(&event) {
			t.Errorf("kind %q reports its payload present with no payload attached", kind)
		}
		attachEventPayload(t, &event, field)
		if !spec.present(&event) {
			t.Errorf("kind %q does not report its %s payload present", kind, field.Name)
		}
		for _, other := range eventKindSpecs {
			if other.kind != kind && other.present(&event) {
				t.Errorf("row %q reports kind %q's %s payload present", other.kind, kind, field.Name)
			}
		}
		if spec.clone == nil {
			t.Errorf("kind %q has no clone function", kind)
		}
		if spec.apply == nil {
			t.Errorf("kind %q has no apply function", kind)
			continue
		}
		name := runtime.FuncForPC(reflect.ValueOf(spec.apply).Pointer()).Name()
		if previous, duplicate := applyNames[name]; duplicate {
			t.Errorf("kinds %q and %q share the apply function %s", previous, kind, name)
		}
		applyNames[name] = kind
	}
}

// TestCloneEventIsolatesEveryKind drives one clone-isolation case per table
// row. The field it populates comes from the independently derived kind-to-
// field mapping, never from the row, so a row bound to the wrong payload
// cannot make the test agree with itself. aliascheck is the same structural
// oracle the sibling jobstore.cloneEvent test uses: it rejects a shared
// pointer, slice backing array or map at any depth, and needs no new case when
// a payload field is added.
func TestCloneEventIsolatesEveryKind(t *testing.T) {
	t.Parallel()
	for _, spec := range eventKindSpecs {
		t.Run(string(spec.kind), func(t *testing.T) {
			t.Parallel()
			field, ok := eventPayloadField(t, spec.kind)
			if !ok {
				t.Fatalf("kind %q has no pointer payload field", spec.kind)
			}
			original := Event{Kind: spec.kind, DelegateID: "dlg_1"}
			payload := attachEventPayload(t, &original, field)
			aliascheck.Populate(payload.Elem(), 8)
			clone := cloneEvent(original)
			if !reflect.DeepEqual(original, clone) {
				t.Fatalf("cloneEvent changed the %s payload:\noriginal: %#v\nclone:    %#v", field.Name, original, clone)
			}
			if shared := aliascheck.FindSharedStorage(reflect.ValueOf(original), reflect.ValueOf(clone), "Event"); shared != "" {
				t.Fatalf("%s: %s", spec.kind, shared)
			}
		})
	}
}

// TestReadersAcceptEveryBatchTheStoreWrites pins the writer/reader contract:
// the store never refuses a batch, so the journal's scanners must return any
// line it wrote intact. The skill body spans several pages of the activity
// reader's 4 MiB budget, so each reader must carry the line across reads.
// TestReadersPlaceNoDefaultLimitOnALine covers how wide a line may be.
func TestReadersAcceptEveryBatchTheStoreWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const width = 9 << 20
	wide := createdEvent("dlg_wide", "")
	wide.Seq = 1
	wide.Created.Descriptor.FrozenSkillNames = []string{"wide"}
	wide.Created.Descriptor.FrozenSkillBodies = []string{strings.Repeat("s", width)}
	if _, _, err := store.AppendBatch(make(State), []Event{wide}); err != nil {
		_ = store.Close()
		t.Fatalf("AppendBatch: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	scanned, _, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if len(scanned) != 1 || len(scanned[0].Created.Descriptor.FrozenSkillBodies[0]) != width {
		t.Fatalf("ScanEvents returned %d events, want the wide batch intact", len(scanned))
	}

	var cursor PageCursor
	var paged []Event
	for {
		page, complete, err := ReadPage(context.Background(), path, &cursor, 4<<20, 1)
		if err != nil {
			t.Fatalf("ReadPage: %v", err)
		}
		paged = append(paged, page...)
		if complete {
			break
		}
	}
	if len(paged) != 1 || len(paged[0].Created.Descriptor.FrozenSkillBodies[0]) != width {
		t.Fatalf("ReadPage returned %d events, want the wide batch intact", len(paged))
	}
}

// TestReadersPlaceNoDefaultLimitOnALine pins that neither reader gives up on a
// line because of its width: a line wider than 128 MiB is framed like any
// other. The line is a hole in a sparse file with no newline, so it costs no
// write and no JSON decode, and a reader that accepts its width reports it as a
// line still being written.
func TestReadersPlaceNoDefaultLimitOnALine(t *testing.T) {
	const width = 129 << 20
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	writeDelegateJournal(t, path, 1)
	committed, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, committed.Size()+width); err != nil {
		t.Fatal(err)
	}

	scanned, diagnostics, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents over a %d-byte line: %v", width, err)
	}
	if len(scanned) != 1 || !diagnostics.TornTail {
		t.Fatalf("ScanEvents returned %d events (torn tail %v), want the committed event and the wide line reported torn", len(scanned), diagnostics.TornTail)
	}

	// Stand the cursor where paging the hole's first 128 MiB leaves it, holding
	// the zero bytes read so far, so one page crosses the width.
	const (
		page    = 4 << 10
		carried = 128 << 20
	)
	cursor := PageCursor{Header: true}
	cursor.Journal.Offset = committed.Size() + carried
	cursor.Journal.Pending = make([]byte, carried, carried+page)
	if _, complete, err := ReadPage(context.Background(), path, &cursor, page, 1); err != nil || complete {
		t.Fatalf("ReadPage past %d bytes of one line = complete %v, error %v, want an incomplete page", carried, complete, err)
	}
	if got := len(cursor.Journal.Pending); got != carried+page {
		t.Fatalf("cursor carries %d bytes of the line, want %d", got, carried+page)
	}
}

// An ACP-owned delegate's journal carries three shapes a native delegate's
// journal never does: the admission receipt record, the descriptor's harness
// owner, and the run's parent turn. The native ceiling is absent on it.
const acpDelegationJournal = `{"version":1}
{"events":[` +
	`{"kind":"delegate_created","seq":1,"delegate_id":"dlg-acp","created":{"descriptor":{"child_session_id":"child-1","transcript_ref":"turns/child-1","owner_session_id":"owner-1","task":"delegated work","agent_type":"acp","acp_harness":"codex","resumable":true,"config":{}}}},` +
	`{"kind":"delegate_run_started","seq":2,"delegate_id":"dlg-acp","run_started":{"generation":1,"trigger":"initial","started_at":"2026-12-09T00:00:00Z","parent_turn_id":"turn-parent"}},` +
	`{"kind":"delegate_admission_recorded","seq":3,"delegate_id":"dlg-acp","admission_recorded":{"operation":"launch","key":"key-1","digest":"sha256:abc","receipt":"cmVjZWlwdC1ieXRlcw=="}}` +
	`]}
`

// A journal written before ACP delegation carries only the native shapes: a
// descriptor with its tool ceiling and a run start with no parent turn.
const nativeDelegationJournal = `{"version":1}
{"events":[` +
	`{"kind":"delegate_created","seq":1,"delegate_id":"dlg-native","created":{"descriptor":{"child_session_id":"child-2","transcript_ref":"turns/child-2","owner_session_id":"owner-2","task":"native work","agent_type":"general","tool_name_ceiling":["communicate"],"resumable":true,"config":{}}}},` +
	`{"kind":"delegate_run_started","seq":2,"delegate_id":"dlg-native","run_started":{"generation":1,"trigger":"initial","started_at":"2026-12-09T00:00:00Z"}}` +
	`]}
`

func writeJournal(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	return path
}

// loadJournal opens and loads a journal through the Store boundary and returns
// the loaded events as their JSON wire shape.
func loadJournal(t *testing.T, path string) []map[string]any {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	events, err := store.Load()
	if err != nil {
		t.Fatalf("load journal: %v", err)
	}
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatalf("marshal loaded events: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode loaded events: %v", err)
	}
	return decoded
}

func objectField(t *testing.T, obj map[string]any, field string) map[string]any {
	t.Helper()
	value, ok := obj[field].(map[string]any)
	if !ok {
		t.Fatalf("field %q is not an object: %v", field, obj[field])
	}
	return value
}

func stringField(t *testing.T, obj map[string]any, field string) string {
	t.Helper()
	value, ok := obj[field].(string)
	if !ok {
		t.Fatalf("field %q is not a string: %v", field, obj[field])
	}
	return value
}

// TestACPDelegationJournalFieldsLoad pins that a journal carrying the ACP
// delegation shapes loads through the strict decoder and keeps every field:
// the admission record with its operation, key, digest and receipt; the
// descriptor's acp_harness with no synthesized tool ceiling; and the run
// start's parent turn.
func TestACPDelegationJournalFieldsLoad(t *testing.T) {
	events := loadJournal(t, writeJournal(t, acpDelegationJournal))
	if len(events) != 3 {
		t.Fatalf("loaded %d events, want 3", len(events))
	}

	descriptor := objectField(t, objectField(t, events[0], "created"), "descriptor")
	if got := stringField(t, descriptor, "acp_harness"); got != "codex" {
		t.Fatalf("descriptor acp_harness = %q, want %q", got, "codex")
	}
	if ceiling, ok := descriptor["tool_name_ceiling"]; ok {
		t.Fatalf("descriptor synthesized tool_name_ceiling %v", ceiling)
	}

	runStarted := objectField(t, events[1], "run_started")
	if got := stringField(t, runStarted, "parent_turn_id"); got != "turn-parent" {
		t.Fatalf("run_started parent_turn_id = %q, want %q", got, "turn-parent")
	}

	if got := stringField(t, events[2], "kind"); got != "delegate_admission_recorded" {
		t.Fatalf("event kind = %q, want %q", got, "delegate_admission_recorded")
	}
	admission := objectField(t, events[2], "admission_recorded")
	for field, want := range map[string]string{
		"operation": "launch",
		"key":       "key-1",
		"digest":    "sha256:abc",
		"receipt":   "cmVjZWlwdC1ieXRlcw==",
	} {
		if got := stringField(t, admission, field); got != want {
			t.Fatalf("admission_recorded %s = %q, want %q", field, got, want)
		}
	}
}

// TestNativeDelegationJournalStillLoads pins that a journal written with only
// the shapes production already persists keeps loading and folding cleanly.
func TestNativeDelegationJournalStillLoads(t *testing.T) {
	events := loadJournal(t, writeJournal(t, nativeDelegationJournal))
	if len(events) != 2 {
		t.Fatalf("loaded %d events, want 2", len(events))
	}
	descriptor := objectField(t, objectField(t, events[0], "created"), "descriptor")
	ceiling, ok := descriptor["tool_name_ceiling"].([]any)
	if !ok || len(ceiling) != 1 || ceiling[0] != "communicate" {
		t.Fatalf("descriptor tool_name_ceiling = %v, want [communicate]", descriptor["tool_name_ceiling"])
	}
	if harness, ok := descriptor["acp_harness"]; ok {
		t.Fatalf("native descriptor carries acp_harness %v", harness)
	}
	if parent, ok := objectField(t, events[1], "run_started")["parent_turn_id"]; ok {
		t.Fatalf("native run_started carries parent_turn_id %v", parent)
	}
}

// The delegate_intent_stated event (docs/specs/2026-10-11-delegate-latest-intent-design.md):
// a running generation's newest stated tool intent, journaled so a retained row
// shows the last intent of a run a daemon restart interrupted. An empty Intent
// folds as a clear. The intent belongs to the open generation and clears when
// that generation settles, so a resumed run never inherits the previous run's
// line.

func intentEvent(id string, generation uint64, intent string) Event {
	return Event{
		Kind:         EventDelegateIntentStated,
		DelegateID:   id,
		IntentStated: &IntentStated{Generation: generation, Intent: intent},
	}
}

// TestJournalHeaderVersionStaysOne pins the compatibility promise the intent
// event rode: the journal header's version is 1, exactly what this build
// reads and writes — a bump would strand every journal a daemon ever wrote,
// so an additive event kind must never move it.
func TestJournalHeaderVersionStaysOne(t *testing.T) {
	if CurrentVersion != 1 {
		t.Fatalf("journal header version = %d, want 1: an additive event kind must not bump it", CurrentVersion)
	}
}

// reportedFinish is a completed run's finish with the reported packet the
// fold requires when no terminal was prepared first.
func reportedFinish(id string, generation uint64) Event {
	packet := reportedPacket("done")
	return finishedEvent(id, generation, OutcomeCompleted, DispositionReported,
		fmt.Sprintf("%s/delivery/%d", id, generation), &packet)
}

// foldedThroughJournal appends events through a real store and returns the
// state folded back from the journal on disk, so the test proves the
// retained-read path (encode, strict decode, fold) rather than only the
// append path's in-memory result.
func foldedThroughJournal(t *testing.T, events ...Event) (State, State) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	live := make(State)
	for i, event := range events {
		event.Seq = uint64(i + 1)
		if event.TS.IsZero() {
			event.TS = time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second)
		}
		_, live, err = store.Append(live, event)
		if err != nil {
			t.Fatalf("Append %q: %v", event.Kind, err)
		}
	}
	read, err := ReadEvents(path)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	folded, err := Fold(read)
	if err != nil {
		t.Fatalf("Fold: %v", err)
	}
	return folded, live
}

func openIntentDelegate(t *testing.T, id string) []Event {
	t.Helper()
	return []Event{
		createdEvent(id, ""),
		startedEvent(id, 1, TriggerInitial),
	}
}

// TestIntentStatedFoldsIntoOpenRun proves the event carries the running
// generation's newest stated intent onto the aggregate, and that the value
// survives the journal round-trip a cold retained read performs.
func TestIntentStatedFoldsIntoOpenRun(t *testing.T) {
	events := openIntentDelegate(t, "dlg_alpha")
	events = append(events, intentEvent("dlg_alpha", 1, "Reading the board's row tests."))
	folded, live := foldedThroughJournal(t, events...)
	for name, state := range map[string]State{"folded": folded, "live": live} {
		aggregate := state["dlg_alpha"]
		if aggregate == nil {
			t.Fatalf("%s: delegate missing from state", name)
		}
		if got := aggregate.LatestIntent; got != "Reading the board's row tests." {
			t.Fatalf("%s: LatestIntent = %q, want %q", name, got, "Reading the board's row tests.")
		}
	}
}

// TestIntentStatedEmptyFoldsAsClear pins the deliberate divergence from
// applyUpdatePosted, which rejects empty payloads: an empty Intent is the
// turn-start clear and must fold, standing down a previously stated line.
func TestIntentStatedEmptyFoldsAsClear(t *testing.T) {
	events := openIntentDelegate(t, "dlg_alpha")
	events = append(events,
		intentEvent("dlg_alpha", 1, "Reading the board's row tests."),
		intentEvent("dlg_alpha", 1, ""),
	)
	folded, _ := foldedThroughJournal(t, events...)
	if got := folded["dlg_alpha"].LatestIntent; got != "" {
		t.Fatalf("empty intent did not clear the standing line: LatestIntent = %q", got)
	}
}

// TestIntentStatedRejectsForeignGeneration proves the open-run guard: an
// event for a generation other than the open one errors, and the folded
// state keeps the standing line.
func TestIntentStatedRejectsForeignGeneration(t *testing.T) {
	events := openIntentDelegate(t, "dlg_alpha")
	events = append(events, intentEvent("dlg_alpha", 1, "Reading the board's row tests."))
	folded, _ := foldedThroughJournal(t, events...)
	state := clonedState(t, folded)
	stale := intentEvent("dlg_alpha", 2, "Words from another run.")
	if err := Apply(state, stale); err == nil {
		t.Fatal("Apply accepted an intent event for a generation that is not open")
	}
	if got := state["dlg_alpha"].LatestIntent; got != "Reading the board's row tests." {
		t.Fatalf("rejected event changed the standing line: LatestIntent = %q", got)
	}
}

// TestIntentStatedRejectsClosedRun proves a settled run no longer takes
// intent: the event errors against a closed generation.
func TestIntentStatedRejectsClosedRun(t *testing.T) {
	events := openIntentDelegate(t, "dlg_alpha")
	events = append(events,
		reportedFinish("dlg_alpha", 1),
	)
	folded, _ := foldedThroughJournal(t, events...)
	state := clonedState(t, folded)
	if err := Apply(state, intentEvent("dlg_alpha", 1, "Late words.")); err == nil {
		t.Fatal("Apply accepted an intent event for a settled run")
	}
}

// TestRunFinishClearsIntent proves applyRunFinished retires the line with the
// outcome, so the frame field and the read field agree on a settled row.
func TestRunFinishClearsIntent(t *testing.T) {
	events := openIntentDelegate(t, "dlg_alpha")
	events = append(events,
		intentEvent("dlg_alpha", 1, "Reading the board's row tests."),
		reportedFinish("dlg_alpha", 1),
	)
	folded, _ := foldedThroughJournal(t, events...)
	if got := folded["dlg_alpha"].LatestIntent; got != "" {
		t.Fatalf("run finish left the intent standing: LatestIntent = %q", got)
	}
}

// TestNewGenerationStartsEmptyIntent proves a resumed run never inherits the
// previous run's line: run start clears whatever the settled generation said.
func TestNewGenerationStartsEmptyIntent(t *testing.T) {
	events := openIntentDelegate(t, "dlg_alpha")
	events = append(events,
		intentEvent("dlg_alpha", 1, "Reading the board's row tests."),
		reportedFinish("dlg_alpha", 1),
		startedEvent("dlg_alpha", 2, TriggerOwnerInput),
	)
	folded, _ := foldedThroughJournal(t, events...)
	if got := folded["dlg_alpha"].LatestIntent; got != "" {
		t.Fatalf("new generation inherited the previous run's intent: LatestIntent = %q", got)
	}
}

// TestSuccessiveIntentEventsAdvanceRevisionTwice proves LatestIntent joined
// publicProjection: without the membership, an intent frame carries the
// already-applied projection revision and the store's strictly-greater join
// silently discards it while reads alone serve the value.
func TestSuccessiveIntentEventsAdvanceRevisionTwice(t *testing.T) {
	events := openIntentDelegate(t, "dlg_alpha")
	folded, _ := foldedThroughJournal(t, events...)
	state := clonedState(t, folded)
	before := state["dlg_alpha"].ProjectionRevision
	if err := Apply(state, intentEvent("dlg_alpha", 1, "First call.")); err != nil {
		t.Fatalf("Apply first intent: %v", err)
	}
	if err := Apply(state, intentEvent("dlg_alpha", 1, "Second call.")); err != nil {
		t.Fatalf("Apply second intent: %v", err)
	}
	if got := state["dlg_alpha"].ProjectionRevision - before; got != 2 {
		t.Fatalf("two successive intent events advanced ProjectionRevision by %d, want 2", got)
	}
	if got := state["dlg_alpha"].LatestIntent; got != "Second call." {
		t.Fatalf("newest intent did not win: LatestIntent = %q", got)
	}
}

// TestIntentEventEnvelopeValidation pins the envelope rules for the new kind:
// a matching payload validates, a missing payload does not, and two payloads
// never ride one event.
func TestIntentEventEnvelopeValidation(t *testing.T) {
	valid := intentEvent("dlg_alpha", 1, "Reading the board's row tests.")
	if err := validateEventEnvelope(valid); err != nil {
		t.Fatalf("validating a matching intent event: %v", err)
	}
	missing := intentEvent("dlg_alpha", 1, "Reading the board's row tests.")
	missing.IntentStated = nil
	if err := validateEventEnvelope(missing); err == nil {
		t.Fatal("envelope accepted an event whose payload was missing")
	}
	overfull := intentEvent("dlg_alpha", 1, "Reading the board's row tests.")
	overfull.AttentionChanged = &DelegateAttentionChanged{NeedsAttention: true}
	if err := validateEventEnvelope(overfull); err == nil {
		t.Fatal("envelope accepted an event carrying two payloads")
	}
}

// clonedState branches a folded state so a rejected Apply on the copy cannot
// disturb the aggregate the caller still reads.
func clonedState(t *testing.T, state State) State {
	t.Helper()
	clone, err := shareState(state)
	if err != nil {
		t.Fatalf("shareState: %v", err)
	}
	return clone
}

// artifactsSubdir lets these tests spell the leaf of the session artifacts
// layout from schema.SessionArtifactsDir independently of the helper under
// test.
const artifactsSubdir = "artifacts"

func TestDelegateArtifactsDir_LivesUnderDelegationState(t *testing.T) {
	t.Parallel()
	const stateDir = "state-root"
	got, err := ArtifactsDir(stateDir, "sess_child")
	if err != nil {
		t.Fatalf("ArtifactsDir: %v", err)
	}
	want := filepath.Join(stateDir, schema.SessionsSubdir, "sess_child", artifactsSubdir)
	if got != want {
		t.Fatalf("ArtifactsDir = %q, want %q", got, want)
	}

	if _, err := ArtifactsDir("", "sess_child"); err == nil {
		t.Fatal("empty state dir accepted")
	}
	if _, err := ArtifactsDir(stateDir, "../escape"); err == nil {
		t.Fatal("invalid session id accepted")
	}
}

// TestEnsureDelegateArtifactsDir_RefusesNonDirectoryCollisions pins that a
// planted regular file or symlink at either the session dir or the artifacts
// leaf is refused and left untouched, rather than followed or deleted.
func TestEnsureDelegateArtifactsDir_RefusesNonDirectoryCollisions(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessions := schema.SessionsDir(stateDir)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}

	// A regular file where the session dir belongs is refused and kept.
	sessionFile := filepath.Join(sessions, "sess_file")
	if err := os.WriteFile(sessionFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write session file: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, "sess_file"); err == nil {
		t.Fatal("regular file at session path accepted")
	}
	if _, err := os.Lstat(sessionFile); err != nil {
		t.Fatalf("session file removed by cleanup: %v", err)
	}

	// A regular file where the artifacts leaf belongs is refused and kept.
	child := "sess_leaf"
	if err := os.MkdirAll(filepath.Join(sessions, child), 0o700); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	leafFile := filepath.Join(sessions, child, artifactsSubdir)
	if err := os.WriteFile(leafFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write leaf file: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, child); err == nil {
		t.Fatal("regular file at artifacts leaf accepted")
	}
	if _, err := os.Lstat(leafFile); err != nil {
		t.Fatalf("leaf file removed by cleanup: %v", err)
	}

	// A symlink where the artifacts leaf belongs is refused, and both the link
	// and its target are preserved.
	linkChild := "sess_leaf_link"
	if err := os.MkdirAll(filepath.Join(sessions, linkChild), 0o700); err != nil {
		t.Fatalf("mkdir link child: %v", err)
	}
	leafTarget := t.TempDir()
	leafLink := filepath.Join(sessions, linkChild, artifactsSubdir)
	if err := os.Symlink(leafTarget, leafLink); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, linkChild); err == nil {
		t.Fatal("symlinked artifacts leaf accepted")
	}
	if _, err := os.Lstat(leafLink); err != nil {
		t.Fatalf("leaf symlink removed by cleanup: %v", err)
	}
	if _, err := os.Lstat(leafTarget); err != nil {
		t.Fatalf("leaf symlink target removed by cleanup: %v", err)
	}

	// A symlinked session dir is refused and kept (skipped where symlinks need
	// privilege).
	link := filepath.Join(sessions, "sess_link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, "sess_link"); err == nil {
		t.Fatal("symlinked session dir accepted")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("symlink removed by cleanup: %v", err)
	}
}

// TestRemoveDelegateArtifacts_SymlinkedSessionDirRemovesLinkNotTarget pins that
// a symlink planted at the session dir is removed as a link, never followed
// into a target directory's artifacts tree.
func TestRemoveDelegateArtifacts_SymlinkedSessionDirRemovesLinkNotTarget(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessions := schema.SessionsDir(stateDir)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	target := t.TempDir()
	if err := os.MkdirAll(filepath.Join(target, artifactsSubdir), 0o700); err != nil {
		t.Fatalf("mkdir target artifacts: %v", err)
	}
	keep := filepath.Join(target, artifactsSubdir, "keep.md")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatalf("write target artifact: %v", err)
	}
	link := filepath.Join(sessions, "sess_link_rm")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if err := RemoveArtifactsDir(stateDir, "sess_link_rm"); err != nil {
		t.Fatalf("RemoveArtifactsDir: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("session symlink not removed: err=%v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("target artifacts deleted through the symlink: %v", err)
	}
}

// TestRemoveDelegateArtifacts_SymlinkedSessionsDirRefused pins the outermost
// guard: a symlink planted at the shared sessions dir is refused before any
// traversal, leaving both the link and the target's artifacts untouched.
func TestRemoveDelegateArtifacts_SymlinkedSessionsDirRefused(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	target := t.TempDir()
	child := "sess_nested"
	if err := os.MkdirAll(filepath.Join(target, child, artifactsSubdir), 0o700); err != nil {
		t.Fatalf("mkdir target tree: %v", err)
	}
	keep := filepath.Join(target, child, artifactsSubdir, "keep.md")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatalf("write target artifact: %v", err)
	}
	sessions := schema.SessionsDir(stateDir)
	if err := os.Symlink(target, sessions); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if err := RemoveArtifactsDir(stateDir, child); err == nil {
		t.Fatal("symlinked sessions dir accepted")
	}
	if _, err := os.Lstat(sessions); err != nil {
		t.Fatalf("sessions symlink removed: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("target artifact deleted through the sessions symlink: %v", err)
	}
}

// TestRemoveDelegateArtifacts_EmptyStateDirIsNoOp pins that disposing a child in
// a session with no durable state dir (a supported non-durable mode) reports no
// cleanup failure, since no artifacts directory was ever created.
func TestRemoveDelegateArtifacts_EmptyStateDirIsNoOp(t *testing.T) {
	t.Parallel()
	if err := RemoveArtifactsDir("", "sess_none"); err != nil {
		t.Fatalf("RemoveArtifactsDir with empty state dir = %v, want nil", err)
	}
	if err := RemoveArtifactsDir("   ", "sess_none"); err != nil {
		t.Fatalf("RemoveArtifactsDir with blank state dir = %v, want nil", err)
	}
}

// TestEnsureDelegateArtifactsDir_RefusesSymlinkedSessionsDir pins the create
// path's outermost guard: a symlink planted at the shared sessions dir is
// refused before any traversal, leaving both the link and the target's
// artifacts tree untouched.
func TestEnsureDelegateArtifactsDir_RefusesSymlinkedSessionsDir(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	target := t.TempDir()
	child := "sess_nested_create"
	if err := os.MkdirAll(filepath.Join(target, child, artifactsSubdir), 0o700); err != nil {
		t.Fatalf("mkdir target tree: %v", err)
	}
	keep := filepath.Join(target, child, artifactsSubdir, "keep.md")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatalf("write target artifact: %v", err)
	}
	sessions := schema.SessionsDir(stateDir)
	if err := os.Symlink(target, sessions); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if _, err := EnsureArtifactsDir(stateDir, child); err == nil {
		t.Fatal("symlinked sessions dir accepted")
	}
	if _, err := os.Lstat(sessions); err != nil {
		t.Fatalf("sessions symlink removed: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("target artifact deleted through the sessions symlink: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Descriptor.RestoreFrozenSkillBodies
// ---------------------------------------------------------------------------

func TestRestoreFrozenSkillBodiesEmptyNamesEmptyBodies(t *testing.T) {
	t.Parallel()
	bodies, err := (Descriptor{}).RestoreFrozenSkillBodies()
	if err != nil || bodies != nil {
		t.Fatalf("expected nil/nil for empty input")
	}
}

func TestRestoreFrozenSkillBodiesNamesWithBodiesMismatch(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{FrozenSkillBodies: []string{"body1"}}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for bodies without names")
	}
}

func TestRestoreFrozenSkillBodiesNamesWithoutBodies(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{FrozenSkillNames: []string{"skill1"}}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for names without bodies")
	}
}

func TestRestoreFrozenSkillBodiesCountMismatch(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1", "s2"},
		FrozenSkillBodies: []string{"body1"},
	}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for count mismatch")
	}
}

func TestRestoreFrozenSkillBodiesEmptyBody(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1"},
		FrozenSkillBodies: []string{"  "},
	}
	_, err := descriptor.RestoreFrozenSkillBodies()
	if err == nil {
		t.Fatalf("expected error for empty body")
	}
}

func TestRestoreFrozenSkillBodiesValid(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1", "s2"},
		FrozenSkillBodies: []string{"body1", "body2"},
	}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(bodies) != 2 || bodies[0] != "body1" || bodies[1] != "body2" {
		t.Fatalf("bodies = %v", bodies)
	}
}

func TestRestoreFrozenSkillBodiesPreservesSavedBytes(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1", "s2"},
		FrozenSkillBodies: []string{"  body1\n", "body2  "},
	}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(bodies) != 2 || bodies[0] != "  body1\n" || bodies[1] != "body2  " {
		t.Fatalf("bodies = %q, want saved bytes unchanged", bodies)
	}
}

func TestRestoreFrozenSkillBodiesReturnedSliceCannotMutateDescriptor(t *testing.T) {
	t.Parallel()
	const savedBody = "body1"
	descriptor := Descriptor{
		FrozenSkillNames:  []string{"s1"},
		FrozenSkillBodies: []string{savedBody},
	}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bodies[0] = "mutated"
	if descriptor.FrozenSkillBodies[0] != savedBody {
		t.Fatalf("returned slice mutation changed descriptor body: %q", descriptor.FrozenSkillBodies[0])
	}
}

// TestCovRestoreFrozenSkillBodies covers Descriptor.RestoreFrozenSkillBodies.
func TestCovRestoreFrozenSkillBodies(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{}
	// Both empty — nil, no error.
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil || bodies != nil {
		t.Fatalf("both empty: bodies=%v err=%v", bodies, err)
	}

	// Names empty but bodies present — error.
	descriptor = Descriptor{FrozenSkillBodies: []string{"body1"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("bodies without names: bodies=%v err=%v", bodies, err)
	}

	// Names present but bodies empty — error.
	descriptor = Descriptor{FrozenSkillNames: []string{"skill1"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("names without bodies: bodies=%v err=%v", bodies, err)
	}

	// Mismatched lengths — error.
	descriptor = Descriptor{FrozenSkillNames: []string{"s1"}, FrozenSkillBodies: []string{"b1", "b2"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("mismatched lengths: bodies=%v err=%v", bodies, err)
	}

	// Empty body — error.
	descriptor = Descriptor{FrozenSkillNames: []string{"s1"}, FrozenSkillBodies: []string{"  "}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err == nil || bodies != nil {
		t.Fatalf("empty body: bodies=%v err=%v", bodies, err)
	}

	// Valid.
	descriptor = Descriptor{FrozenSkillNames: []string{"s1", "s2"}, FrozenSkillBodies: []string{"body1", "body2"}}
	bodies, err = descriptor.RestoreFrozenSkillBodies()
	if err != nil || len(bodies) != 2 || bodies[0] != "body1" || bodies[1] != "body2" {
		t.Fatalf("valid: bodies=%v err=%v", bodies, err)
	}
}

func TestS5Cov_RestoreFrozenSkillBodies(t *testing.T) {
	t.Parallel()
	descriptor := Descriptor{}
	// No names, no bodies → (nil, nil).
	if bodies, err := descriptor.RestoreFrozenSkillBodies(); err != nil || bodies != nil {
		t.Errorf("empty → %v, %v", bodies, err)
	}
	// Names without bodies → error.
	descriptor = Descriptor{FrozenSkillNames: []string{"tdd"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("names without bodies should error")
	}
	// Bodies without names → error.
	descriptor = Descriptor{FrozenSkillBodies: []string{"body"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("bodies without names should error")
	}
	// Count mismatch → error.
	descriptor = Descriptor{FrozenSkillNames: []string{"a", "b"}, FrozenSkillBodies: []string{"body"}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("count mismatch should error")
	}
	// A blank body → error.
	descriptor = Descriptor{FrozenSkillNames: []string{"a"}, FrozenSkillBodies: []string{"  "}}
	if _, err := descriptor.RestoreFrozenSkillBodies(); err == nil {
		t.Error("blank body should error")
	}
	// Success.
	descriptor = Descriptor{FrozenSkillNames: []string{"a", "b"}, FrozenSkillBodies: []string{"ba", "bb"}}
	bodies, err := descriptor.RestoreFrozenSkillBodies()
	if err != nil || len(bodies) != 2 {
		t.Errorf("success case failed: %v %v", bodies, err)
	}
}
