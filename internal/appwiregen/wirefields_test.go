package appwiregen

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type embeddedBase struct {
	Shared   string `json:"shared"`
	Inner    string `json:"inner"`
	Untagged string
}

type EmbeddedTagged struct {
	Conflict string `json:"conflict"`
}

type EmbeddedUntagged struct {
	Conflict string
}

type flattening struct {
	embeddedBase
	EmbeddedTagged
	EmbeddedUntagged
	Shared  string `json:"shared"`
	Named   embeddedBase
	Skipped string `json:"-"`
	hidden  string
}

// The walker's field list is exactly the members encoding/json writes, so it
// is checked against encoding/json itself: an outer field hides a deeper one
// of the same name, a tagged field beats an untagged one at the same depth,
// unexported embedded structs still contribute their exported fields, and
// json:"-" and unexported fields are absent.
func TestWireFieldsMatchEncodingJSON(t *testing.T) {
	value := flattening{
		embeddedBase:     embeddedBase{Shared: "deep", Inner: "inner", Untagged: "untagged"},
		EmbeddedTagged:   EmbeddedTagged{Conflict: "tagged"},
		EmbeddedUntagged: EmbeddedUntagged{Conflict: "untagged"},
		Shared:           "outer",
		Skipped:          "skipped",
		hidden:           "hidden",
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		t.Fatal(err)
	}
	want := slices.Sorted(maps.Keys(members))

	var got []string
	for _, f := range WireFields(reflect.TypeFor[flattening]()) {
		got = append(got, f.Name)
	}
	sorted := slices.Clone(got)
	slices.Sort(sorted)
	if !slices.Equal(sorted, want) {
		t.Fatalf("WireFields = %v, encoding/json writes %v", got, want)
	}
	if string(members["shared"]) != `"outer"` || string(members["conflict"]) != `"tagged"` {
		t.Fatalf("encoding/json resolved conflicts differently than the test assumes: %s", data)
	}
	for _, f := range WireFields(reflect.TypeFor[flattening]()) {
		if f.Name == "shared" && len(f.Index) != 1 {
			t.Fatalf("shared resolved to the embedded field at index %v", f.Index)
		}
		if f.Name == "conflict" && f.Field.Tag.Get("json") != "conflict" {
			t.Fatal("conflict resolved to the untagged field")
		}
	}
}

// Two fields of the same name at equal depth and rank cancel each other out:
// encoding/json writes neither, and so does the walker.
func TestWireFieldsDropsCanceledFields(t *testing.T) {
	type left struct {
		Same string
	}
	type right struct {
		Same string
	}
	type canceled struct {
		left
		right
	}
	data, err := json.Marshal(canceled{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != "{}" {
		t.Fatalf("encoding/json wrote %s, want the canceled field absent", data)
	}
	for _, f := range WireFields(reflect.TypeFor[canceled]()) {
		t.Fatalf("WireFields kept %q, which encoding/json cancels out", f.Name)
	}
}

// A tag name encoding/json would not accept falls back to the field's Go
// name, exactly as encoding/json does.
func TestWireFieldsFallsBackOverInvalidTagName(t *testing.T) {
	type invalid struct {
		Value string `json:"two words"` //nolint:tagliatelle // invalid on purpose: encoding/json falls back to the field name.
	}
	data, err := json.Marshal(invalid{})
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range WireFields(reflect.TypeFor[invalid]()) {
		got = append(got, f.Name)
	}
	if !slices.Equal(got, slices.Sorted(maps.Keys(members))) {
		t.Fatalf("WireFields = %v, encoding/json writes %v", got, members)
	}
}

// At equal depth, a tagged field beats an untagged one of the same name.
func TestWireFieldsTaggedBeatsUntagged(t *testing.T) {
	type tagged struct {
		Same string `json:"Same"` //nolint:tagliatelle // must byte-equal the untagged field's name to build the conflict.
	}
	type untagged struct {
		Same int
	}
	type pair struct {
		tagged
		untagged
	}
	fields := WireFields(reflect.TypeFor[pair]())
	if len(fields) != 1 || fields[0].Field.Type.Kind() != reflect.String {
		t.Fatalf("WireFields = %+v, want the tagged field to win", fields)
	}
}

// A field reached through an embedded pointer struct: encoding/json drops
// every such field while the pointer is nil, which no generated client
// models, so the walker refuses the shape at generation time rather than
// letting an emitter invent a rule.
func TestWireFieldsRejectsEmbeddedPointerField(t *testing.T) {
	type inner struct {
		Value string
	}
	type viaPointer struct {
		*inner
	}
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("an embedded pointer field must fail the walk")
		} else if !strings.Contains(fmt.Sprint(r), "embedded pointer") {
			t.Fatalf("panic = %v, want the embedded-pointer explanation", r)
		}
	}()
	WireFields(reflect.TypeFor[viaPointer]())
}
