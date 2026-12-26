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
	"Origin", "Model", "Manager", "MCPToolsEnabled", "CreatedAt", "UpdatedAt", "LastTurnEndedAt", "LastMessage",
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
	"Capabilities", "CapabilitiesKnown", "Manager",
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
	changeSliceAppend
	changeMapEntry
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

func collectFieldChanges(typ reflect.Type, path string, steps []fieldStep, sliceLen, mapLen int, out *[]fieldChange, unexported *[]string) {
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
		collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 'p'}), sliceLen, mapLen, out, unexported)
	case reflect.Slice:
		// The fixture fills every slice to sliceLen elements; walk all of them
		// so a hash that reads only one element is caught at both two- and
		// one-element shapes.
		*out = append(*out, fieldChange{
			name: stepName(steps) + " (append)", path: path, steps: slices.Clone(steps),
			kind: changeSliceAppend,
		})
		for index := range sliceLen {
			collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 's', index: index}), sliceLen, mapLen, out, unexported)
		}
	case reflect.Map:
		if mapLen > 0 {
			*out = append(*out, fieldChange{
				name: stepName(steps) + " (map key)", path: path, steps: slices.Clone(steps),
				kind: changeMapKey,
			})
			collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 'm'}), sliceLen, mapLen, out, unexported)
		}
		*out = append(*out, fieldChange{
			name: stepName(steps) + " (add entry)", path: path, steps: slices.Clone(steps),
			kind: changeMapEntry,
		})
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
			collectFieldChanges(f.Type, fp, append(slices.Clone(steps), fieldStep{op: 'f', field: f.Name}), sliceLen, mapLen, out, unexported)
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
		case changeSliceAppend:
			return changeSliceAppendValue(v)
		case changeMapEntry:
			return changeMapEntryValue(v)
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
	if !v.CanSet() {
		return false
	}
	if v.IsNil() {
		v.Set(reflect.New(v.Type().Elem()))
		return true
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

func changeSliceAppendValue(v reflect.Value) bool {
	if !v.CanSet() {
		return false
	}
	elem := reflect.New(v.Type().Elem()).Elem()
	fillNonZeroWithShape(elem, 2, 1)
	v.Set(reflect.Append(v, elem))
	return true
}

func changeMapEntryValue(v reflect.Value) bool {
	if !v.CanSet() || v.Type().Key().Kind() != reflect.String {
		return false
	}
	key := reflect.New(v.Type().Key()).Elem()
	key.SetString("added")
	for n := 0; v.MapIndex(key).IsValid(); n++ {
		key.SetString("added-" + strconv.Itoa(n))
	}
	value := reflect.New(v.Type().Elem()).Elem()
	fillNonZeroWithShape(value, 2, 1)
	if v.IsNil() {
		v.Set(reflect.MakeMap(v.Type()))
	}
	v.SetMapIndex(key, value)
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

func fullSessionMeta(sliceLen, mapLen int) schema.SessionMeta {
	var meta schema.SessionMeta
	fillNonZeroWithShape(reflect.ValueOf(&meta).Elem(), sliceLen, mapLen)
	return meta
}

func fingerprintRootOfMeta(meta schema.SessionMeta) uint64 {
	return rootFingerprint([]PastEntry{{row: rowFromMeta(meta)}})
}

func fullLiveEntry(sliceLen, mapLen int) LiveEntry {
	var entry LiveEntry
	fillNonZeroWithShape(reflect.ValueOf(&entry).Elem(), sliceLen, mapLen)
	entry.probedName = "probed"
	entry.subagentsListed = true
	return entry
}

func fingerprintOfEntry(entry LiveEntry) uint64 {
	return rosterFingerprint(map[string]LiveEntry{entry.SessionID: entry})
}

// checkFieldChanges changes every leaf field, pointer nilness and map key of
// typ one at a time and asserts the fingerprint moves exactly for fields the
// row shows.
func checkFieldChanges(t *testing.T, typ reflect.Type, newBase func() reflect.Value, fingerprint func(reflect.Value) uint64, shown []string, sliceLen, mapLen int) []string {
	t.Helper()
	baseFP := fingerprint(newBase())
	var changes []fieldChange
	var unexported []string
	collectFieldChanges(typ, "", nil, sliceLen, mapLen, &changes, &unexported)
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
	collectionShapes := []struct {
		name             string
		sliceLen, mapLen int
	}{
		{"two-element slices and one-entry maps", 2, 1},
		{"one-element slices and one-entry maps", 1, 1},
		{"empty slices and one-entry maps", 0, 1},
		{"one-element slices and empty maps", 1, 0},
	}
	for _, tc := range []struct {
		name       string
		isSubagent bool
		shown      []string
	}{
		{"root", false, fingerprintShownMetaFields},
		{"subagent", true, fingerprintShownSubagentFields},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, shape := range collectionShapes {
				t.Run(shape.name, func(t *testing.T) {
					newBase := func() reflect.Value {
						meta := fullSessionMeta(shape.sliceLen, shape.mapLen)
						meta.IsSubagent = tc.isSubagent
						return reflect.ValueOf(&meta).Elem()
					}
					unexported := checkFieldChanges(t, reflect.TypeFor[schema.SessionMeta](), newBase, func(v reflect.Value) uint64 {
						return fingerprintRootOfMeta(v.Interface().(schema.SessionMeta))
					}, tc.shown, shape.sliceLen, shape.mapLen)
					if len(unexported) != 0 {
						t.Fatalf("SessionMeta has unexported fields %v, which this test cannot change", unexported)
					}
				})
			}
		})
	}

	t.Run("roster", func(t *testing.T) {
		for _, shape := range collectionShapes {
			t.Run(shape.name, func(t *testing.T) {
				newBase := func() reflect.Value {
					entry := fullLiveEntry(shape.sliceLen, shape.mapLen)
					return reflect.ValueOf(&entry).Elem()
				}
				unexported := checkFieldChanges(t, reflect.TypeFor[LiveEntry](), newBase, func(v reflect.Value) uint64 {
					return fingerprintOfEntry(v.Interface().(LiveEntry))
				}, fingerprintShownRosterFields, shape.sliceLen, shape.mapLen)
				if !slices.Equal(unexported, []string{"probedName", "subagentsListed"}) {
					t.Fatalf("LiveEntry unexported fields = %v, want probedName and subagentsListed", unexported)
				}
			})
		}
		baseFP := fingerprintOfEntry(fullLiveEntry(2, 1))
		changedProbeName := fullLiveEntry(2, 1)
		changedProbeName.probedName = "probed-other"
		if fingerprintOfEntry(changedProbeName) == baseFP {
			t.Error("changing shown field probedName did not move the roster fingerprint")
		}
		changedListed := fullLiveEntry(2, 1)
		changedListed.subagentsListed = false
		if fingerprintOfEntry(changedListed) != baseFP {
			t.Error("changing not-shown field subagentsListed moved the roster fingerprint")
		}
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

	t.Run("roster empty child watch map", func(t *testing.T) {
		withoutWatches := fullLiveEntry(2, 1)
		withoutWatches.ChildWatches = nil
		baseFP := fingerprintOfEntry(withoutWatches)
		changed := CloneLiveEntry(withoutWatches)
		changed.Status = withoutWatches.Status + "-changed"
		if fingerprintOfEntry(changed) == baseFP {
			t.Error("changing Status with an empty child watch map did not move the roster fingerprint")
		}
	})
}

// Values the rows cannot tell apart hash alike: map entries in another
// insertion order, lists in another report order, nested copies, a nil task
// aggregate and the empty one, and a turn end inside the same millisecond.
func TestFingerprintTreatsEquivalentValuesAlike(t *testing.T) {
	watch := func(id string) appwire.EvenerWatchInfo {
		return appwire.EvenerWatchInfo{ID: id, Source: "self", Active: true}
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
