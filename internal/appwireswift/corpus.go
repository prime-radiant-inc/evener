package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
)

// corpusFileName is the conformance corpus in the test target's Fixtures.
const corpusFileName = "conformance.json"

// corpusDepth bounds how many levels of nested structs a full value fills.
// Every type has its own full case, so a shallow bound still sets every field
// of every type; the bound only limits how much of each nested value repeats.
const corpusDepth = 2

// corpusCase is one Go-encoded value the Swift test decodes and re-encodes.
type corpusCase struct {
	Type    string `json:"type"`
	Variant string `json:"variant"`
	// Arm is the union arm a union case must decode as, or "unknown".
	Arm  string          `json:"arm,omitempty"`
	JSON json.RawMessage `json:"json"`
}

// corpusUnknownValue is a string no Go constant declares, so an open enum or
// a union must keep it as an unknown value.
const corpusUnknownValue = "a-value-this-client-has-never-seen"

// handwrittenCorpus gives the hand-written types their cases: every value
// whose shape differs, since the zero value is not a valid one for them.
var handwrittenCorpus = map[reflect.Type][]any{
	reflect.TypeFor[appwire.NavigationInvalidationTarget](): {
		appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetManifest, Revision: 7},
		// A scoped target writes its revision even when it is zero.
		appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetPinCatalog},
		appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetSection, Section: "needs_you", Revision: 3},
		appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetPinSection, SectionID: "pin-1", Revision: 4},
		appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetCatalog, Catalog: "projects", Revision: 5},
		appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetProject, ProjectKey: "project-1", Revision: 6},
		appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetAllLoadedProjects},
	},
}

// buildCorpus encodes, with Go's own encoding/json, a full and a zero value of
// every generated struct (and, when it has collection fields, one whose
// collections are empty), every hand-written type's valid shapes, a known and
// an unknown value of every open enum, and every arm of every union result.
func buildCorpus(model *catalogModel) []byte {
	reg := model.reg
	var cases []corpusCase
	add := func(typeName, variant, arm string, value any) {
		data, err := json.Marshal(value)
		if err != nil {
			panic(fmt.Sprintf("appwireswift: Go cannot encode the %s %s corpus value: %v", variant, typeName, err))
		}
		cases = append(cases, corpusCase{Type: typeName, Variant: variant, Arm: arm, JSON: data})
	}

	structNames := make([]string, 0, len(reg.structs))
	for name := range reg.structs {
		structNames = append(structNames, name)
	}
	slices.Sort(structNames)
	for _, name := range structNames {
		t := reg.structs[name].goType
		add(name, "full", "", newFiller(reg).value(t, 0, "value").Interface())
		add(name, "zero", "", reflect.Zero(t).Interface())
		if empty, ok := emptyCollections(t); ok {
			add(name, "empty collections", "", empty.Interface())
		}
	}
	// Queue projections retain a row for each input, even when cloning its
	// selections yields a nil slice. Marshal the same mixed rows a daemon serves.
	add("QueueState", "queue with sparse selections", "", appwire.QueueState{
		Depth: 3, Revision: 7, IDs: []string{"plain", "skill", "command"},
		SkillNames:   [][]string{nil, {"review"}, {}},
		CommandNames: [][]string{{}, nil, {"pkg:check"}},
		Mentions:     [][]appwire.InputMention{nil, {{Kind: "skill", Name: "review", Offset: 2}}, nil},
	})

	handwritten := make([]reflect.Type, 0, len(handwrittenTypes))
	for t := range handwrittenTypes {
		handwritten = append(handwritten, t)
	}
	sort.Slice(handwritten, func(i, j int) bool { return handwritten[i].Name() < handwritten[j].Name() })
	for _, t := range handwritten {
		values := handwrittenCorpus[t]
		if len(values) == 0 {
			panic("appwireswift: hand-written type " + t.Name() + " has no corpus values")
		}
		for i, value := range values {
			add(reg.byType[t], fmt.Sprintf("shape%d", i+1), "", value)
		}
	}

	enumNames := make([]string, 0, len(reg.enums))
	for name := range reg.enums {
		enumNames = append(enumNames, name)
	}
	slices.Sort(enumNames)
	for _, name := range enumNames {
		add(name, "known", "", reg.enums[name].values[0].value)
		add(name, "unknown", "", corpusUnknownValue)
	}

	for _, union := range model.unions {
		for _, arm := range union.arms {
			add(union.name, "arm "+arm.typeName, arm.typeName, newFiller(reg).value(arm.goType, 0, "value").Interface())
		}
		unknown := map[string]string{}
		for _, d := range union.arms[0].discriminators {
			unknown[d[0]] = corpusUnknownValue
		}
		add(union.name, "unknown arm", "unknown", unknown)
	}

	var b bytes.Buffer
	b.WriteString("{\"cases\": [\n")
	for i, c := range cases {
		line, err := json.Marshal(c)
		if err != nil {
			panic("appwireswift: encode corpus case: " + err.Error())
		}
		b.Write(line)
		if i < len(cases)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("]}\n")
	return b.Bytes()
}

// emptyCollections returns t's zero value with every slice and map field set
// to a non-nil empty collection, and whether t has any such field. Go writes
// nil and empty differently under omitzero and nullable, so the zero and full
// values alone cannot show that Swift keeps them apart.
func emptyCollections(t reflect.Type) (reflect.Value, bool) {
	v := reflect.New(t).Elem()
	found := false
	for _, wf := range wireFields(t) {
		if wf.index[0] >= t.NumField() {
			// A field a custom marshaler adds has no place in the Go struct.
			continue
		}
		field := v.FieldByIndex(wf.index)
		switch {
		case field.Kind() == reflect.Slice && field.Type().Elem().Kind() != reflect.Uint8:
			field.Set(reflect.MakeSlice(field.Type(), 0, 0))
		case field.Kind() == reflect.Map:
			field.Set(reflect.MakeMap(field.Type()))
		default:
			continue
		}
		found = true
	}
	return v, found
}

// filler builds deterministic values with every field set: strings name the
// field they fill, numbers count up, booleans are true, collections hold one
// element, and enum-typed strings take the type's first known value.
type filler struct {
	reg     *registry
	counter int
}

func newFiller(reg *registry) *filler {
	return &filler{reg: reg}
}

// corpusTime is the full value of every time.Time field.
var corpusTime = time.Date(2026, time.January, 2, 3, 4, 5, 600_000_000, time.UTC)

func (f *filler) next() int {
	f.counter++
	return f.counter
}

// value returns a filled value of t. depth counts the named structs above it;
// at corpusDepth a struct is left zero and a pointer to one left nil.
func (f *filler) value(t reflect.Type, depth int, name string) reflect.Value {
	v := reflect.New(t).Elem()
	switch {
	case t == rawMessageType:
		v.SetBytes([]byte(`{"key":["value",1,true,null,2.5]}`))
	case t == timeTimeType:
		v.Set(reflect.ValueOf(corpusTime))
	case t.Kind() == reflect.Interface:
		v.Set(reflect.ValueOf(map[string]any{"key": "value"}))
	case t.Kind() == reflect.Pointer:
		if t.Elem().Kind() == reflect.Struct && t.Elem() != timeTimeType && depth >= corpusDepth {
			return v
		}
		pointer := reflect.New(t.Elem())
		pointer.Elem().Set(f.value(t.Elem(), depth, name))
		v.Set(pointer)
	case t.Kind() == reflect.String:
		if model, ok := f.reg.enums[swiftTypeName(t.Name())]; ok && model.goType == t {
			v.SetString(model.values[0].value)
		} else {
			v.SetString(name)
		}
	case t.Kind() == reflect.Bool:
		v.SetBool(true)
	case isSignedKind(t.Kind()):
		v.SetInt(int64(f.next()))
	case isUnsignedKind(t.Kind()):
		v.SetUint(uint64(f.next()))
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		v.SetFloat(float64(f.next()) + 0.5)
	case t.Kind() == reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte(name))
			break
		}
		slice := reflect.MakeSlice(t, 1, 1)
		slice.Index(0).Set(f.value(t.Elem(), depth, name))
		v.Set(slice)
	case t.Kind() == reflect.Map:
		m := reflect.MakeMap(t)
		key := reflect.New(t.Key()).Elem()
		key.SetString("key")
		m.SetMapIndex(key, f.value(t.Elem(), depth, name))
		v.Set(m)
	case t.Kind() == reflect.Struct:
		if values, ok := handwrittenCorpus[t]; ok {
			v.Set(reflect.ValueOf(values[0]))
			break
		}
		if depth >= corpusDepth {
			return v
		}
		f.fillStruct(v, depth+1)
	default:
		panic(fmt.Sprintf("appwireswift: no corpus value for kind %s (%s)", t.Kind(), t))
	}
	return v
}

// fillStruct sets every settable field of v, embedded structs at the same
// depth, then its discriminator fields to their fixed literals.
func (f *filler) fillStruct(v reflect.Value, depth int) {
	t := v.Type()
	for i := range t.NumField() {
		sf := t.Field(i)
		field := v.Field(i)
		if !field.CanSet() {
			continue
		}
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			name = sf.Name
		}
		if sf.Anonymous {
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				pointer := reflect.New(ft.Elem())
				f.fillStruct(pointer.Elem(), depth)
				field.Set(pointer)
				continue
			}
			if ft.Kind() == reflect.Struct {
				f.fillStruct(field, depth)
				continue
			}
		}
		field.Set(f.value(sf.Type, depth, name))
	}
	for jsonName, literal := range appwire.StringDiscriminators[t] {
		for i := range t.NumField() {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			if name == jsonName {
				v.Field(i).SetString(literal)
			}
		}
	}
}
