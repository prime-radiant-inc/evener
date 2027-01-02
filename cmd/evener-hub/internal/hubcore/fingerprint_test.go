package hubcore

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// The expected shown fields are written out here, not read from
// shownMetaFields or rosterShownFields, so these tests pin the fingerprint
// contract even when a production list loses or narrows a field.
var fingerprintShownMetaFields = []string{
	"ID", "Name", "ForkLabel", "ParentSessionID", "IsSubagent", "WorkspaceRef",
	"Origin", "Model", "Manager", "ProjectManager", "MCPToolsEnabled", "CreatedAt", "UpdatedAt", "LastTurnEndedAt", "LastMessage",
	"TurnCount", "AcceptedInputTurns", "ObservedBy",
	"WorktreePath", "WorktreeManaged", "WorktreeRestoreRoot",
	"EnvInfo.WorkingDir", "EnvInfo.GitBranch", "EnvInfo.GitOriginURL", "JobTreeRootSessionID",
}

var fingerprintShownSubagentFields = []string{
	"ID", "ParentSessionID", "JobTreeRootSessionID", "IsSubagent",
}

var fingerprintShownRosterFields = []string{
	"SessionID",
	"probedName",
	"Status", "ActiveTurnID", "ActiveTurnStartedAt", "ProbeState", "Crashed", "PendingAsk", "AwaitingAnswer", "PendingEscalation",
	"PendingEscalations.EscalationID",
	"PendingQuestion", "PendingAskState", "Failure",
	"Capabilities", "CapabilitiesKnown", "Manager", "ProjectManager",
	"RunningSubagentIDs", "RunningSubagentStates", "ChildWatches", "ChildQuotaWaits",
	"RunningJobs.JobID", "RunningJobs.JobType", "RunningJobs.Status",
	"RunningJobs.Command", "RunningJobs.Task", "RunningJobs.Reason", "RunningJobs.Intent",
	"CompletedJobs.JobID", "CompletedJobs.JobType", "CompletedJobs.Status",
	"CompletedJobs.Command", "CompletedJobs.Task", "CompletedJobs.Reason",
	"Watches",
	"Lifecycle.Phase", "Lifecycle.TimeoutMillis", "Lifecycle.EligibleSince",
	"Lifecycle.Deadline", "Lifecycle.Failure", "Lifecycle.Blockers", "LifecycleFresh",
	"Tasks.Total", "Tasks.Done", "Tasks.Cancelled", "Tasks.Current",
	"Subagents", "LastTurnEndedAt", "LastMessage", "CurrentModel",
}

// fieldStep crosses one value boundary: a struct field, pointer or slice
// element, or map value.
type fieldStep struct {
	op    byte
	field string
	index int
}

type changeKind uint8

const (
	changeLeaf changeKind = iota
	changePointerNil
	changeMapKey
)

type fieldChange struct {
	name  string
	path  string
	steps []fieldStep
	kind  changeKind
}

func stepName(steps []fieldStep) string {
	var b strings.Builder
	for _, s := range steps {
		switch s.op {
		case 'f':
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(s.field)
		case 'p':
			b.WriteByte('*')
		case 's':
			if s.index == 0 {
				b.WriteString("[]")
			} else {
				b.WriteByte('[')
				b.WriteString(strconv.Itoa(s.index))
				b.WriteByte(']')
			}
		case 'm':
			b.WriteString("{}")
		}
	}
	return b.String()
}

// fingerprintSliceLen is two: every slice in the fixture has two elements so
// the walk also changes a later element.
const fingerprintSliceLen = 2

func collectFieldChanges(typ reflect.Type, path string, steps []fieldStep, out *[]fieldChange, unexported *[]string) {
	if typ == reflect.TypeFor[time.Time]() {
		*out = append(*out, fieldChange{name: stepName(steps), path: path, steps: slices.Clone(steps), kind: changeLeaf})
		return
	}
	switch typ.Kind() {
	case reflect.Pointer:
		*out = append(*out, fieldChange{
			name: stepName(steps) + " (pointer)", path: path, steps: slices.Clone(steps),
			kind: changePointerNil,
		})
		collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 'p'}), out, unexported)
	case reflect.Slice:
		for index := range fingerprintSliceLen {
			collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 's', index: index}), out, unexported)
		}
	case reflect.Map:
		*out = append(*out, fieldChange{
			name: stepName(steps) + " (map key)", path: path, steps: slices.Clone(steps),
			kind: changeMapKey,
		})
		collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 'm'}), out, unexported)
	case reflect.Struct:
		for f := range typ.Fields() {
			fp := f.Name
			if path != "" {
				fp = path + "." + f.Name
			}
			if f.PkgPath != "" {
				*unexported = append(*unexported, fp)
				continue
			}
			collectFieldChanges(f.Type, fp, append(slices.Clone(steps), fieldStep{op: 'f', field: f.Name}), out, unexported)
		}
	default:
		*out = append(*out, fieldChange{name: stepName(steps), path: path, steps: slices.Clone(steps), kind: changeLeaf})
	}
}

// changeLeafAt walks steps and changes the value it reaches by kind: a leaf
// value, a pointer set to nil, or a map key renamed.
func changeLeafAt(v reflect.Value, steps []fieldStep, kind changeKind) bool {
	if len(steps) == 0 {
		switch kind {
		case changeLeaf:
			return changeLeafValue(v)
		case changePointerNil:
			return changePointerValue(v)
		case changeMapKey:
			return changeMapKeyValue(v)
		}
		return false
	}
	s := steps[0]
	switch s.op {
	case 'f':
		return changeLeafAt(v.FieldByName(s.field), steps[1:], kind)
	case 'p':
		return !v.IsNil() && changeLeafAt(v.Elem(), steps[1:], kind)
	case 's':
		return s.index < v.Len() && changeLeafAt(v.Index(s.index), steps[1:], kind)
	case 'm':
		keys := sortedMapKeys(v)
		if len(keys) == 0 {
			return false
		}
		elem := reflect.New(v.Type().Elem()).Elem()
		elem.Set(v.MapIndex(keys[0]))
		if !changeLeafAt(elem, steps[1:], kind) {
			return false
		}
		v.SetMapIndex(keys[0], elem)
		return true
	}
	return false
}

func changeLeafValue(v reflect.Value) bool {
	if !v.CanSet() {
		return false
	}
	if v.Type() == reflect.TypeFor[time.Time]() {
		v.Set(reflect.ValueOf(v.Interface().(time.Time).Add(time.Second)))
		return true
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "-changed")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(v.Uint() + 1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(v.Float() + 1)
	default:
		return false
	}
	return true
}

func changePointerValue(v reflect.Value) bool {
	if !v.CanSet() || v.IsNil() {
		return false
	}
	v.Set(reflect.Zero(v.Type()))
	return true
}

func changeMapKeyValue(v reflect.Value) bool {
	if !v.CanSet() || v.Type().Key().Kind() != reflect.String || v.Len() == 0 {
		return false
	}
	keys := sortedMapKeys(v)
	old := keys[0]
	newKey := reflect.New(v.Type().Key()).Elem()
	newKey.SetString(old.String() + "-changed")
	v.SetMapIndex(newKey, v.MapIndex(old))
	v.SetMapIndex(old, reflect.Value{})
	return true
}

func fieldPathShown(path string, shown []string) bool {
	for _, p := range shown {
		if path == p || strings.HasPrefix(path, p+".") {
			return true
		}
	}
	return false
}

func containerPathShown(path string, shown []string) bool {
	if fieldPathShown(path, shown) {
		return true
	}
	for _, p := range shown {
		if strings.HasPrefix(p, path+".") {
			return true
		}
	}
	return false
}

func fullSessionMeta() schema.SessionMeta {
	var meta schema.SessionMeta
	fillNonZero(reflect.ValueOf(&meta).Elem())
	meta.ObservedBy = []string{"observer-1", "observer-2"}
	return meta
}

func fingerprintRootOfMeta(meta schema.SessionMeta) uint64 {
	return rootFingerprint([]PastEntry{{row: rowFromMeta(meta)}})
}

func fullLiveEntry() LiveEntry {
	var entry LiveEntry
	fillNonZero(reflect.ValueOf(&entry).Elem())
	entry.SessionID = "s1"
	entry.Entry.SessionID = "s1"
	entry.probedName = "probed"
	entry.subagentsListed = true
	entry.PendingEscalations[0].EscalationID = "esc-1"
	entry.PendingEscalations[1].EscalationID = "esc-2"
	entry.RunningSubagentIDs = []string{"x", "child-2"}
	entry.RunningJobs[0].JobID, entry.RunningJobs[1].JobID = "job-1", "job-2"
	entry.CompletedJobs[0].JobID, entry.CompletedJobs[1].JobID = "done-1", "done-2"
	for i := range entry.Watches {
		setFingerprintWatch(&entry.Watches[i], "watch-"+strconv.Itoa(i+1))
	}
	for _, watches := range entry.ChildWatches {
		for i := range watches {
			setFingerprintWatch(&watches[i], "child-watch-"+strconv.Itoa(i+1))
		}
	}
	entry.RunningSubagentStates = map[string]string{"x": appwire.ThreadStatusActive}
	entry.PendingAskState.Calls[0].CallID, entry.PendingAskState.Calls[1].CallID = "call-1", "call-2"
	entry.Lifecycle.Blockers[0].SessionID, entry.Lifecycle.Blockers[1].SessionID = "blocker-1", "blocker-2"
	return entry
}

func setFingerprintWatch(w *appwire.EvenerWatchInfo, id string) {
	w.ID = id
	w.Source = "self"
	w.CreatedAt = "2026-09-26T12:00:00Z"
	w.DeliveryTimes = []string{"2026-09-26T12:00:01Z", "2026-09-26T12:00:02Z"}
	w.Cadence = []appwire.EvenerWatchCadence{
		{Kind: "every", Seconds: 30, DerivedNextFireAt: "2026-09-26T12:01:00Z"},
		{Kind: "events", Every: 3, Filter: "status=error"},
	}
}

func fingerprintOfEntry(entry LiveEntry) uint64 {
	return rosterFingerprint(map[string]LiveEntry{entry.SessionID: entry})
}

// checkFieldChanges changes every leaf field, pointer nilness and map key of
// typ one at a time and asserts the fingerprint moves exactly for fields the
// row shows.
func checkFieldChanges(t *testing.T, typ reflect.Type, newBase func() reflect.Value, fingerprint func(reflect.Value) uint64, shown []string) []string {
	t.Helper()
	baseFP := fingerprint(newBase())
	var changes []fieldChange
	var unexported []string
	collectFieldChanges(typ, "", nil, &changes, &unexported)
	for _, ch := range changes {
		isShown := fieldPathShown(ch.path, shown)
		if ch.kind != changeLeaf {
			isShown = containerPathShown(ch.path, shown)
		}
		t.Run(ch.name, func(t *testing.T) {
			v := newBase()
			if !changeLeafAt(v, ch.steps, ch.kind) {
				t.Fatalf("could not change %s", ch.path)
			}
			moved := fingerprint(v) != baseFP
			if isShown && !moved {
				t.Errorf("changing shown field %s did not move the fingerprint", ch.path)
			}
			if !isShown && moved {
				t.Errorf("changing not-shown field %s moved the fingerprint", ch.path)
			}
		})
	}
	return unexported
}

// Changing any field the row shows moves the fingerprint, nested fields
// included, and changing any field the row does not show leaves it alone. The
// expected shown paths are independent of the production lists; the walk is
// over every field of the root type so a field dropped from the hash fails.
func TestFingerprintMovesWhenAnyShownFieldChanges(t *testing.T) {
	for _, tc := range []struct {
		name       string
		isSubagent bool
		shown      []string
	}{
		{"root", false, fingerprintShownMetaFields},
		{"subagent", true, fingerprintShownSubagentFields},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newBase := func() reflect.Value {
				meta := fullSessionMeta()
				meta.IsSubagent = tc.isSubagent
				return reflect.ValueOf(&meta).Elem()
			}
			unexported := checkFieldChanges(t, reflect.TypeFor[schema.SessionMeta](), newBase, func(v reflect.Value) uint64 {
				return fingerprintRootOfMeta(v.Interface().(schema.SessionMeta))
			}, tc.shown)
			if len(unexported) != 0 {
				t.Fatalf("SessionMeta has unexported fields %v, which this test cannot change", unexported)
			}
		})
	}

	t.Run("roster", func(t *testing.T) {
		newBase := func() reflect.Value {
			entry := fullLiveEntry()
			return reflect.ValueOf(&entry).Elem()
		}
		unexported := checkFieldChanges(t, reflect.TypeFor[LiveEntry](), newBase, func(v reflect.Value) uint64 {
			return fingerprintOfEntry(v.Interface().(LiveEntry))
		}, fingerprintShownRosterFields)
		if !slices.Equal(unexported, []string{"probedName", "subagentsListed"}) {
			t.Fatalf("LiveEntry unexported fields = %v, want probedName and subagentsListed", unexported)
		}
		baseFP := fingerprintOfEntry(fullLiveEntry())
		changedProbeName := fullLiveEntry()
		changedProbeName.probedName = "probed-other"
		if fingerprintOfEntry(changedProbeName) == baseFP {
			t.Error("changing shown field probedName did not move the roster fingerprint")
		}
		changedListed := fullLiveEntry()
		changedListed.subagentsListed = false
		if fingerprintOfEntry(changedListed) != baseFP {
			t.Error("changing not-shown field subagentsListed moved the roster fingerprint")
		}
	})

	// Field-bearing collection shapes the fixed walk does not cover, each one
	// a state the daemon writers publish (see report.md).
	t.Run("reachable collection shapes", func(t *testing.T) {
		watch := func(id string, cadence appwire.EvenerWatchCadence) appwire.EvenerWatchInfo {
			return appwire.EvenerWatchInfo{ID: id, Source: "self", CreatedAt: "2026-09-26T12:00:00Z", Active: true, Deliveries: 2, DeliveryTimes: []string{"2026-09-26T12:00:01Z", "2026-09-26T12:00:02Z"}, Cadence: []appwire.EvenerWatchCadence{cadence}}
		}
		base := LiveEntry{
			SessionID:          "s1",
			Status:             appwire.ThreadStatusActive,
			PendingEscalations: []appwire.SandboxEscalationRequested{{EscalationID: "esc-1", Tool: "write_file"}},
			Watches:            []appwire.EvenerWatchInfo{watch("watch-1", appwire.EvenerWatchCadence{Kind: "events"})},
			RunningSubagentIDs: []string{"child-1", "child-2"},
			ChildWatches: map[string][]appwire.EvenerWatchInfo{
				"child-1": {watch("child-watch-1", appwire.EvenerWatchCadence{Kind: "events"})},
			},
		}
		baseFP := fingerprintOfEntry(base)
		changed := func(name string, change func(*LiveEntry)) {
			t.Helper()
			entry := CloneLiveEntry(base)
			change(&entry)
			if fingerprintOfEntry(entry) == baseFP {
				t.Errorf("%s did not move the roster fingerprint", name)
			}
		}
		changed("second approval with a distinct ID", func(e *LiveEntry) {
			e.PendingEscalations = append(e.PendingEscalations, appwire.SandboxEscalationRequested{EscalationID: "esc-2", Tool: "write_file"})
		})
		changed("event cadence throttle", func(e *LiveEntry) { e.Watches[0].Cadence[0].Every = 3 })
		changed("event cadence filter", func(e *LiveEntry) { e.Watches[0].Cadence[0].Filter = "status=error" })
		changed("second watched child", func(e *LiveEntry) {
			e.ChildWatches["child-2"] = []appwire.EvenerWatchInfo{watch("child-watch-2", appwire.EvenerWatchCadence{Kind: "events"})}
		})
		changed("delivery ring rebuilt empty", func(e *LiveEntry) { e.Watches[0].DeliveryTimes = nil })
	})

	t.Run("entry set", func(t *testing.T) {
		root := PastEntry{row: rowFromMeta(schema.SessionMeta{ID: "r", Name: "root"})}
		sub := PastEntry{row: rowFromMeta(schema.SessionMeta{ID: "s", IsSubagent: true, ParentSessionID: "r", JobTreeRootSessionID: "r"})}
		withSub := rootFingerprint([]PastEntry{root, sub})
		if rootFingerprint([]PastEntry{root}) == withSub {
			t.Error("removing a subagent did not move the root fingerprint")
		}
		other := PastEntry{row: rowFromMeta(schema.SessionMeta{ID: "s2", IsSubagent: true, ParentSessionID: "r", JobTreeRootSessionID: "r"})}
		if rootFingerprint([]PastEntry{root, other}) == withSub {
			t.Error("renaming a subagent did not move the root fingerprint")
		}
	})
}

// Values the rows cannot tell apart hash alike: map entries in another
// insertion order, lists in another report order, nested copies, a nil task
// aggregate and the empty one, and a turn end inside the same millisecond.
func TestFingerprintTreatsEquivalentValuesAlike(t *testing.T) {
	watch := func(id string) appwire.EvenerWatchInfo {
		w := appwire.EvenerWatchInfo{Active: true}
		setFingerprintWatch(&w, id)
		return w
	}
	job := func(id string) appwire.EvenerJobInfo {
		return appwire.EvenerJobInfo{JobID: id, JobType: "shell", Status: "running"}
	}
	failure := func(title string) *appwire.ThreadFailure {
		return &appwire.ThreadFailure{Title: title, Cause: &appwire.DiagnosticCause{Kind: "provider"}}
	}

	t.Run("roster", func(t *testing.T) {
		at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
		base := LiveEntry{
			SessionID:             "s1",
			Status:                appwire.ThreadStatusActive,
			RunningSubagentIDs:    []string{"a", "b"},
			RunningSubagentStates: map[string]string{"a": "idle", "b": "active"},
			RunningJobs:           []appwire.EvenerJobInfo{job("1"), job("2")},
			CompletedJobs:         []appwire.EvenerJobInfo{job("3"), job("4")},
			Watches:               []appwire.EvenerWatchInfo{watch("w1"), watch("w2")},
			ChildWatches: map[string][]appwire.EvenerWatchInfo{
				"a": {watch("x"), watch("y")},
				"b": {watch("z")},
			},
			ChildQuotaWaits: map[string]*appwire.ThreadFailure{
				"a": failure("first"),
				"b": failure("second"),
			},
			Tasks:           &appwire.TaskAggregate{},
			LastTurnEndedAt: at.Add(123 * time.Microsecond),
		}
		same := LiveEntry{
			SessionID:             "s1",
			Status:                appwire.ThreadStatusActive,
			RunningSubagentIDs:    []string{"b", "a"},
			RunningSubagentStates: map[string]string{"b": "active", "a": "idle"},
			RunningJobs:           []appwire.EvenerJobInfo{job("2"), job("1")},
			CompletedJobs:         []appwire.EvenerJobInfo{job("4"), job("3")},
			Watches:               []appwire.EvenerWatchInfo{watch("w2"), watch("w1")},
			ChildWatches: map[string][]appwire.EvenerWatchInfo{
				"b": {watch("z")},
				"a": {watch("y"), watch("x")},
			},
			ChildQuotaWaits: map[string]*appwire.ThreadFailure{
				"b": failure("second"),
				"a": failure("first"),
			},
			Tasks:           &appwire.TaskAggregate{},
			LastTurnEndedAt: at.Add(987 * time.Microsecond),
		}
		baseFP := fingerprintOfEntry(base)
		if got := fingerprintOfEntry(same); got != baseFP {
			t.Errorf("equivalent roster entries hash differently: %d vs %d", got, baseFP)
		}
		if !slices.Equal(same.RunningSubagentIDs, []string{"b", "a"}) {
			t.Errorf("fingerprinting reordered RunningSubagentIDs: %v, want [b a]", same.RunningSubagentIDs)
		}
		if len(same.RunningJobs) != 2 || same.RunningJobs[0].JobID != "2" || same.RunningJobs[1].JobID != "1" {
			t.Errorf("fingerprinting reordered RunningJobs: %+v, want ids [2 1]", same.RunningJobs)
		}
		if len(same.CompletedJobs) != 2 || same.CompletedJobs[0].JobID != "4" || same.CompletedJobs[1].JobID != "3" {
			t.Errorf("fingerprinting reordered CompletedJobs: %+v, want ids [4 3]", same.CompletedJobs)
		}
		if len(same.Watches) != 2 || same.Watches[0].ID != "w2" || same.Watches[1].ID != "w1" {
			t.Errorf("fingerprinting reordered Watches: %+v, want ids [w2 w1]", same.Watches)
		}
		if child := same.ChildWatches["a"]; len(child) != 2 || child[0].ID != "y" || child[1].ID != "x" {
			t.Errorf("fingerprinting reordered ChildWatches[a]: %+v, want ids [y x]", same.ChildWatches["a"])
		}
		if child := same.ChildWatches["b"]; len(child) != 1 || child[0].ID != "z" {
			t.Errorf("fingerprinting reordered ChildWatches[b]: %+v, want id [z]", same.ChildWatches["b"])
		}
		changedOnlyWatch := CloneLiveEntry(base)
		changedOnlyWatch.ChildWatches["b"] = []appwire.EvenerWatchInfo{watch("z2")}
		if got := fingerprintOfEntry(changedOnlyWatch); got == baseFP {
			t.Error("changing a child's only watch did not move the roster fingerprint")
		}
		removedOnlyWatch := CloneLiveEntry(base)
		delete(removedOnlyWatch.ChildWatches, "b")
		if got := fingerprintOfEntry(removedOnlyWatch); got == baseFP {
			t.Error("removing a child's only watch did not move the roster fingerprint")
		}
		absentTasks := base
		absentTasks.Tasks = nil
		if got := fingerprintOfEntry(absentTasks); got != baseFP {
			t.Errorf("nil and empty task state hash differently: %d vs %d", got, baseFP)
		}
		if got := fingerprintOfEntry(CloneLiveEntry(base)); got != baseFP {
			t.Errorf("a separately owned clone hashes differently: %d vs %d", got, baseFP)
		}
		if base.RunningSubagentIDs[0] != "a" || base.RunningJobs[0].JobID != "1" || base.Watches[0].ID != "w1" || base.ChildWatches["a"][0].ID != "x" {
			t.Error("fingerprinting reordered the caller's lists")
		}
	})

	t.Run("root", func(t *testing.T) {
		base := time.Unix(1_700_000_000, 0).UTC()
		root := func() PastEntry {
			return PastEntry{row: rowFromMeta(schema.SessionMeta{
				ID: "root-a", Name: "root a", Model: "model", LastMessage: "last",
				CreatedAt: base, UpdatedAt: base, LastTurnEndedAt: base,
				ObservedBy: []string{"observer-b", "observer-c"},
				EnvInfo:    schema.EnvironmentInfo{WorkingDir: "/work", GitBranch: "main"},
			})}
		}
		sub := func(name string, position int) PastEntry {
			m := schema.SessionMeta{ID: "sub-a", Name: name, IsSubagent: true, ParentSessionID: "root-a", JobTreeRootSessionID: "root-a", UpdatedAt: time.Unix(int64(position), 0)}
			return PastEntry{row: rowFromMeta(m)}
		}
		first := rootFingerprint([]PastEntry{root(), sub("first name", 1)})
		if got := rootFingerprint([]PastEntry{sub("other name", 9), root()}); got != first {
			t.Error("a subagent's name, UpdatedAt or position moved the root fingerprint")
		}
		if got := rootFingerprint([]PastEntry{root()}); got == first {
			t.Error("removing a subagent did not move the root fingerprint")
		}
	})
}
