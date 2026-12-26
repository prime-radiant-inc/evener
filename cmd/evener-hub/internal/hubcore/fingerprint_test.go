package hubcore

import (
	"reflect"
	"slices"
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

// fieldStep walks one level into a value: a struct field, a pointer or slice
// element, or a map value.
type fieldStep struct {
	op    byte // 'f'ield, 'p'ointer, 's'lice, 'm'ap value
	field string
}

type changeKind int

const (
	changeLeaf changeKind = iota
	changePointer
	changeSlice
	changeMap
	changeMapKey
)

type fieldChange struct {
	name      string
	path      string
	steps     []fieldStep
	kind      changeKind
	container bool
}

func renderFieldSteps(steps []fieldStep) string {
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
			b.WriteString("[]")
		case 'm':
			b.WriteString("{}")
		}
	}
	return b.String()
}

func collectFieldChanges(typ reflect.Type, path string, steps []fieldStep, out *[]fieldChange, unexported *[]string) {
	if typ == reflect.TypeFor[time.Time]() {
		*out = append(*out, fieldChange{name: renderFieldSteps(steps), path: path, steps: slices.Clone(steps), kind: changeLeaf})
		return
	}
	switch typ.Kind() {
	case reflect.Pointer:
		*out = append(*out, fieldChange{name: renderFieldSteps(steps) + " (pointer)", path: path, steps: slices.Clone(steps), kind: changePointer, container: true})
		collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 'p'}), out, unexported)
	case reflect.Slice:
		*out = append(*out, fieldChange{name: renderFieldSteps(steps) + " (slice)", path: path, steps: slices.Clone(steps), kind: changeSlice, container: true})
		collectFieldChanges(typ.Elem(), path, append(slices.Clone(steps), fieldStep{op: 's'}), out, unexported)
	case reflect.Map:
		*out = append(*out, fieldChange{name: renderFieldSteps(steps) + " (map)", path: path, steps: slices.Clone(steps), kind: changeMap, container: true})
		*out = append(*out, fieldChange{name: renderFieldSteps(steps) + " (map key)", path: path, steps: slices.Clone(steps), kind: changeMapKey})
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
		*out = append(*out, fieldChange{name: renderFieldSteps(steps), path: path, steps: slices.Clone(steps), kind: changeLeaf})
	}
}

func mutateAt(v reflect.Value, steps []fieldStep, change func(reflect.Value) bool) bool {
	if len(steps) == 0 {
		return change(v)
	}
	s := steps[0]
	switch s.op {
	case 'f':
		return mutateAt(v.FieldByName(s.field), steps[1:], change)
	case 'p':
		if v.IsNil() {
			return false
		}
		return mutateAt(v.Elem(), steps[1:], change)
	case 's':
		if v.Len() == 0 {
			return false
		}
		return mutateAt(v.Index(0), steps[1:], change)
	case 'm':
		keys := sortedMapKeys(v)
		if len(keys) == 0 {
			return false
		}
		elem := reflect.New(v.Type().Elem()).Elem()
		elem.Set(v.MapIndex(keys[0]))
		if !mutateAt(elem, steps[1:], change) {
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
	if v.IsNil() {
		v.Set(reflect.New(v.Type().Elem()))
		return true
	}
	v.Set(reflect.Zero(v.Type()))
	return true
}

func changeSliceValue(v reflect.Value) bool {
	if v.Len() == 0 {
		return false
	}
	v.Set(reflect.MakeSlice(v.Type(), 0, 0))
	return true
}

func changeMapValue(v reflect.Value) bool {
	if v.Len() == 0 {
		return false
	}
	v.Set(reflect.MakeMap(v.Type()))
	return true
}

func changeMapKeyValue(v reflect.Value) bool {
	if v.Type().Key().Kind() != reflect.String || v.Len() == 0 {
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

func applyFieldChange(root reflect.Value, ch fieldChange) bool {
	switch ch.kind {
	case changeLeaf:
		return mutateAt(root, ch.steps, changeLeafValue)
	case changePointer:
		return mutateAt(root, ch.steps, changePointerValue)
	case changeSlice:
		return mutateAt(root, ch.steps, changeSliceValue)
	case changeMap:
		return mutateAt(root, ch.steps, changeMapValue)
	case changeMapKey:
		return mutateAt(root, ch.steps, changeMapKeyValue)
	}
	return false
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
	return meta
}

func fingerprintRootOfMeta(meta schema.SessionMeta) uint64 {
	return rootFingerprint([]PastEntry{{row: rowFromMeta(meta)}})
}

func fullLiveEntry() LiveEntry {
	var entry LiveEntry
	fillNonZero(reflect.ValueOf(&entry).Elem())
	entry.probedName = "probed"
	entry.subagentsListed = true
	return entry
}

func fingerprintOfEntry(entry LiveEntry) uint64 {
	return rosterFingerprint(map[string]LiveEntry{"s1": entry})
}

// Changing any field the row shows moves the fingerprint, nested fields
// included, and changing any field the row does not show leaves it alone. The
// expected shown paths are independent of the production lists; the walk is
// over every field of the root type so a field dropped from the hash fails.
func TestFingerprintMovesWhenAnyShownFieldChanges(t *testing.T) {
	t.Run("root", func(t *testing.T) {
		base := fullSessionMeta()
		base.IsSubagent = false
		baseFP := fingerprintRootOfMeta(base)
		var changes []fieldChange
		var unexported []string
		collectFieldChanges(reflect.TypeFor[schema.SessionMeta](), "", nil, &changes, &unexported)
		if len(unexported) != 0 {
			t.Fatalf("SessionMeta has unexported fields %v, which this test cannot change", unexported)
		}
		for _, ch := range changes {
			shown := ch.path
			isShown := fieldPathShown(shown, fingerprintShownMetaFields)
			if ch.container {
				isShown = containerPathShown(shown, fingerprintShownMetaFields)
			}
			t.Run(ch.name, func(t *testing.T) {
				meta := fullSessionMeta()
				meta.IsSubagent = false
				if !applyFieldChange(reflect.ValueOf(&meta).Elem(), ch) {
					t.Fatalf("could not change %s", ch.path)
				}
				moved := fingerprintRootOfMeta(meta) != baseFP
				if isShown && !moved {
					t.Errorf("changing shown field %s did not move the root fingerprint", ch.path)
				}
				if !isShown && moved {
					t.Errorf("changing not-shown field %s moved the root fingerprint", ch.path)
				}
			})
		}
	})

	t.Run("subagent", func(t *testing.T) {
		base := fullSessionMeta()
		base.IsSubagent = true
		baseFP := fingerprintRootOfMeta(base)
		var changes []fieldChange
		var unexported []string
		collectFieldChanges(reflect.TypeFor[schema.SessionMeta](), "", nil, &changes, &unexported)
		for _, ch := range changes {
			path := ch.path
			isShown := fieldPathShown(path, fingerprintShownSubagentFields)
			if ch.container {
				isShown = containerPathShown(path, fingerprintShownSubagentFields)
			}
			t.Run(ch.name, func(t *testing.T) {
				meta := fullSessionMeta()
				meta.IsSubagent = true
				if !applyFieldChange(reflect.ValueOf(&meta).Elem(), ch) {
					t.Fatalf("could not change %s", ch.path)
				}
				moved := fingerprintRootOfMeta(meta) != baseFP
				if isShown && !moved {
					t.Errorf("changing subagent identity field %s did not move the root fingerprint", ch.path)
				}
				if !isShown && moved {
					t.Errorf("changing subagent field %s moved the root fingerprint", ch.path)
				}
			})
		}
	})

	t.Run("roster", func(t *testing.T) {
		base := fullLiveEntry()
		baseFP := fingerprintOfEntry(base)
		var changes []fieldChange
		var unexported []string
		collectFieldChanges(reflect.TypeFor[LiveEntry](), "", nil, &changes, &unexported)
		if !slices.Equal(unexported, []string{"probedName", "subagentsListed"}) {
			t.Fatalf("LiveEntry unexported fields = %v, want probedName and subagentsListed", unexported)
		}
		for _, ch := range changes {
			shown := ch.path
			isShown := fieldPathShown(shown, fingerprintShownRosterFields)
			if ch.container {
				isShown = containerPathShown(shown, fingerprintShownRosterFields)
			}
			t.Run(ch.name, func(t *testing.T) {
				entry := fullLiveEntry()
				if !applyFieldChange(reflect.ValueOf(&entry).Elem(), ch) {
					t.Fatalf("could not change %s", ch.path)
				}
				moved := fingerprintOfEntry(entry) != baseFP
				if isShown && !moved {
					t.Errorf("changing shown field %s did not move the roster fingerprint", ch.path)
				}
				if !isShown && moved {
					t.Errorf("changing not-shown field %s moved the roster fingerprint", ch.path)
				}
			})
		}
		changedProbeName := base
		changedProbeName.probedName = "probed-other"
		if fingerprintOfEntry(changedProbeName) == baseFP {
			t.Error("changing shown field probedName did not move the roster fingerprint")
		}
		changedListed := base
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
		rosterBase := map[string]LiveEntry{"s1": {SessionID: "s1", Status: appwire.ThreadStatusIdle}}
		rosterRenamed := map[string]LiveEntry{"s2": {SessionID: "s2", Status: appwire.ThreadStatusIdle}}
		if rosterFingerprint(rosterBase) == rosterFingerprint(rosterRenamed) {
			t.Error("renaming a roster session did not move the roster fingerprint")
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
		if got := rootFingerprint([]PastEntry{root(), root()}); got == rootFingerprint([]PastEntry{root()}) {
			t.Error("adding a root row did not move the root fingerprint")
		}
	})
}
