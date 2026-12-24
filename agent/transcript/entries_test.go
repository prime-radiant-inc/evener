package transcript

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Superseded entries are held in another form, and a reader must not be able to
// tell: each yields exactly what the release left, whichever fields that is.
func TestEntriesYieldWhatTheReleaseLeft(t *testing.T) {
	t.Parallel()
	ordinal := uint64(7)
	bare := Entry{Kind: "entry", Seq: 1, MachineryFlagged: true, Turn: schema.Turn{
		Kind: schema.TurnAssistant, Format: 1, TurnID: "turn_1", Message: llm.Message{Role: llm.RoleAssistant},
		ConversationProvenance: &schema.ConversationOutputProvenance{Version: 1, FrontierID: "frontier"},
	}}
	given := []Entry{bare}
	// Every other field of a turn, one at a time, beside the ones that have a place.
	turnType := reflect.TypeFor[schema.Turn]()
	for i := range turnType.NumField() {
		entry := bare
		entry.Seq = len(given) + 1
		field := reflect.ValueOf(&entry.Turn).Elem().Field(i)
		if !field.IsZero() || !setNonZero(field) {
			continue
		}
		given = append(given, entry)
	}
	copied := bare
	copied.Turn.OriginalOrdinal = &ordinal
	dated := bare
	dated.Turn.Timestamp = time.Unix(1, 0).UTC()
	given = append(given, copied, dated, Entry{Kind: "entry"})
	if len(given) < 20 {
		t.Fatalf("only %d entries to compare", len(given))
	}

	entries := EntriesOf(append([]Entry(nil), given...))
	last := Entry{Kind: "entry", Seq: 99, Turn: schema.Turn{Kind: schema.TurnCheckpoint}}
	entries.supersede(func(*Entry) {})
	entries.retained = append(entries.retained, last)

	want := append(append([]Entry(nil), given...), last)
	var forward, backward []Entry
	for i, entry := range entries.All() {
		if i != len(forward) {
			t.Fatalf("index %d for entry %d", i, len(forward))
		}
		forward = append(forward, entry)
	}
	for i, entry := range entries.Backward() {
		if i != len(want)-1-len(backward) {
			t.Fatalf("index %d for entry %d from the end", i, len(backward))
		}
		backward = append(backward, entry)
	}
	if entries.Len() != len(want) || !reflect.DeepEqual(forward, want) {
		t.Errorf("entries read forward differ from what the release left")
	}
	for i := range backward {
		if !reflect.DeepEqual(backward[i], want[len(want)-1-i]) {
			t.Errorf("entry %d read backward = %+v, want %+v", i, backward[i], want[len(want)-1-i])
		}
	}
	for i := range entries.From(len(given)) {
		if i != len(given) {
			t.Errorf("reading from the last entry reached entry %d", i)
		}
	}
}

func TestNilEntriesAreEmpty(t *testing.T) {
	t.Parallel()
	var entries *Entries
	for range entries.All() {
		t.Fatal("nil entries yielded one")
	}
	for range entries.Backward() {
		t.Fatal("nil entries yielded one backward")
	}
	if entries.Len() != 0 || entries.Retained() != nil {
		t.Fatalf("nil entries hold %d", entries.Len())
	}
}

func setNonZero(field reflect.Value) bool {
	switch field.Kind() {
	case reflect.String:
		field.SetString("set")
	case reflect.Bool:
		field.SetBool(true)
	case reflect.Int, reflect.Int64:
		field.SetInt(3)
	case reflect.Pointer:
		field.Set(reflect.New(field.Type().Elem()))
	case reflect.Slice:
		field.Set(reflect.MakeSlice(field.Type(), 1, 1))
	default:
		return false
	}
	return true
}

func TestEntriesReadAppended(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "appended.jsonl")
	writer, err := NewWriter(path, Header{SessionID: "appended"})
	if err != nil {
		t.Fatal(err)
	}
	record := func(text string) {
		t.Helper()
		if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User(text)), RecordOptions{Door: DoorDurable}); err != nil {
			t.Fatal(err)
		}
	}
	readOn := func(entries *Entries, tail string) error {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return entries.ReadAppended(bytes.NewReader(append(content[entries.End():], tail...)))
	}
	record("one")
	resumed, scanned, _, err := OpenWriterForRestore(path, "appended", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	fromStart := EntriesOf(nil)
	for _, text := range []string{"two", "three"} {
		record(text)
		for _, entries := range []*Entries{scanned, fromStart} {
			if err := readOn(entries, `{"kind":"entry"`); err != nil {
				t.Fatal(err)
			}
			if entries.End() != writer.RecordedLength() {
				t.Errorf("read through %d, want %d with the torn line left alone", entries.End(), writer.RecordedLength())
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for name, entries := range map[string]*Entries{"after a scan": scanned, "from the start": fromStart} {
		var texts []string
		for _, entry := range entries.All() {
			texts = append(texts, entry.Turn.Message.Text())
		}
		if !slices.Equal(texts, []string{"one", "two", "three"}) {
			t.Errorf("%s: entries = %q", name, texts)
		}
		end := entries.End()
		if err := readOn(entries, "{not json}\n"); err == nil || entries.Len() != 3 || entries.End() != end {
			t.Errorf("%s: a corrupt record gave %v, %d entries through %d", name, err, entries.Len(), entries.End())
		}
	}
}
