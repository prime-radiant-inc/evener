package skillstate

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// TestSkillReloadSelection_Presence is the exact selection presence table:
// absent (empty/null) vs valid (including an explicit empty array) vs invalid
// (malformed or unknown name), with ordered deduplication.
func TestSkillReloadSelection_Presence(t *testing.T) {
	t.Parallel()
	inventory := map[string]schema.SkillInventoryEntry{"pkg:probe": {}}
	for _, tc := range []struct {
		raw, state string
		names      []string
	}{
		{"", "absent", nil}, {"null", "absent", nil}, {"[]", "valid", []string{}},
		{`["pkg:probe","pkg:probe"]`, "valid", []string{"pkg:probe"}},
		{`["missing"]`, "invalid", nil}, {`"pkg:probe"`, "invalid", nil},
	} {
		got := ParseReloadSelection(json.RawMessage(tc.raw), inventory)
		if got.State != tc.state || !reflect.DeepEqual(got.Names, tc.names) {
			t.Fatalf("raw=%q result=%+v", tc.raw, got)
		}
	}
}

// TestSkillReloadSelection_RequestOrderPreserved pins that deduplication keeps
// the request's order rather than sorting names.
func TestSkillReloadSelection_RequestOrderPreserved(t *testing.T) {
	t.Parallel()
	inventory := map[string]schema.SkillInventoryEntry{
		"pkg:alpha": {},
		"pkg:beta":  {},
		"pkg:gamma": {},
	}
	got := ParseReloadSelection(json.RawMessage(`["pkg:gamma","pkg:alpha","pkg:gamma","pkg:beta","pkg:alpha"]`), inventory)
	if got.State != "valid" || !reflect.DeepEqual(got.Names, []string{"pkg:gamma", "pkg:alpha", "pkg:beta"}) {
		t.Fatalf("result = %+v, want valid in request order without duplicates", got)
	}
}

// TestSkillReloadSelection_ErrorCodes pins the machine error codes that
// distinguish a malformed selection from an unknown skill name.
func TestSkillReloadSelection_ErrorCodes(t *testing.T) {
	t.Parallel()
	inventory := map[string]schema.SkillInventoryEntry{"pkg:probe": {}}
	for _, tc := range []struct {
		raw, errCode string
	}{
		{"", ""}, {"null", ""}, {"[]", ""},
		{`["missing"]`, "unknown_skill"},
		{`"pkg:probe"`, "invalid_selection"},
		{`["pkg:probe",1]`, "invalid_selection"},
		{`[`, "invalid_selection"},
	} {
		got := ParseReloadSelection(json.RawMessage(tc.raw), inventory)
		if got.ErrorCode != tc.errCode {
			t.Fatalf("raw=%q ErrorCode=%q, want %q (result %+v)", tc.raw, got.ErrorCode, tc.errCode, got)
		}
	}
}

// TestSkillReloadElicitation_Blocks covers the elicitation protocol: exactly
// one <skill-reload-selection> block carrying a JSON object with reload_skills.
// Only a valid block is removed from the handed-forward note; missing,
// multiple, or malformed blocks authorize no body load and preserve the note.
func TestSkillReloadElicitation_Blocks(t *testing.T) {
	t.Parallel()
	inventory := map[string]schema.SkillInventoryEntry{"pkg:probe": {}}
	block := func(inner string) string {
		return "<skill-reload-selection>" + inner + "</skill-reload-selection>"
	}
	for _, tc := range []struct {
		name, text, note, state, errCode string
		names                            []string
	}{
		{
			name:  "single valid block removed from opaque free text",
			text:  "keep the token OPAQUE-77\n\n" + block(`{"reload_skills":["pkg:probe","pkg:probe"]}`) + "\n",
			note:  "keep the token OPAQUE-77",
			state: "valid", names: []string{"pkg:probe"},
		},
		{
			name:  "no block leaves note untouched",
			text:  "just a note with no selection",
			note:  "just a note with no selection",
			state: "absent",
		},
		{
			name:    "multiple blocks authorize nothing and preserve the note",
			text:    block(`{"reload_skills":["pkg:probe"]}`) + "\n" + block(`{"reload_skills":[]}`),
			note:    block(`{"reload_skills":["pkg:probe"]}`) + "\n" + block(`{"reload_skills":[]}`),
			state:   "invalid",
			errCode: "invalid_selection",
		},
		{
			name:    "malformed JSON preserves the note",
			text:    "note text\n" + block(`{"reload_skills":["pkg:probe"]`),
			note:    "note text\n" + block(`{"reload_skills":["pkg:probe"]`),
			state:   "invalid",
			errCode: "invalid_selection",
		},
		{
			name:    "unknown names preserve the valid note",
			text:    "keep the token OPAQUE-77\n" + block(`{"reload_skills":["pkg:missing"]}`),
			note:    "keep the token OPAQUE-77\n" + block(`{"reload_skills":["pkg:missing"]}`),
			state:   "invalid",
			errCode: "unknown_skill",
		},
		{
			name:  "incidental skill mentions are not a selection",
			text:  "remember to lean on pkg:probe and its reload_skills behavior later",
			note:  "remember to lean on pkg:probe and its reload_skills behavior later",
			state: "absent",
		},
		{
			name:  "a lone closing tag is prose, not a block",
			text:  "the marker </skill-reload-selection> closes the block",
			note:  "the marker </skill-reload-selection> closes the block",
			state: "absent",
		},
		{
			name:    "an unterminated block is malformed",
			text:    "note text\n<skill-reload-selection>" + `{"reload_skills":[]}`,
			note:    "note text\n<skill-reload-selection>" + `{"reload_skills":[]}`,
			state:   "invalid",
			errCode: "invalid_selection",
		},
		{
			name:  "null selection is absent but the well-formed block is removed",
			text:  "keep the token OPAQUE-77\n" + block(`{"reload_skills":null}`),
			note:  "keep the token OPAQUE-77",
			state: "absent",
		},
		{
			// A block that carries no reload_skills field at all is malformed,
			// not an explicit no-selection: only a block WITH the field may be
			// consumed, so the note survives verbatim for the operator to see.
			name:    "a block without the reload_skills field is malformed and preserves the note",
			text:    "keep the token OPAQUE-77\n" + block(`{}`),
			note:    "keep the token OPAQUE-77\n" + block(`{}`),
			state:   "invalid",
			errCode: "invalid_selection",
		},
		{
			name:  "selection-only explicit empty array reloads none",
			text:  block(`{"reload_skills":[]}`),
			note:  "",
			state: "valid", names: []string{},
		},
		{
			name:    "a non-array selection is invalid and preserves the note",
			text:    "note text\n" + block(`{"reload_skills":"pkg:probe"}`),
			note:    "note text\n" + block(`{"reload_skills":"pkg:probe"}`),
			state:   "invalid",
			errCode: "invalid_selection",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note, sel := ParseReloadElicitation(tc.text, inventory)
			if note != tc.note || sel.State != tc.state || !reflect.DeepEqual(sel.Names, tc.names) || sel.ErrorCode != tc.errCode {
				t.Fatalf("text=%q\nnote=%q want %q\nselection=%+v want state=%q names=%v err=%q",
					tc.text, note, tc.note, sel, tc.state, tc.names, tc.errCode)
			}
		})
	}
}

// TestSkillInventoryNamesOmitsDescriptions pins that the nudge's input carries
// names only: the descriptions stay on the elicitation summaries.
func TestSkillInventoryNamesOmitsDescriptions(t *testing.T) {
	t.Parallel()
	inventory := map[string]schema.SkillInventoryEntry{
		"scope:probe": {Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-probe-description"}},
	}
	names := InventoryNames(inventory)
	if !slices.Equal(names, []string{"scope:probe"}) {
		t.Fatalf("InventoryNames = %v, want [scope:probe]", names)
	}
}

// TestSkillInventorySummaries_SortedWithDescriptionFallback pins deterministic
// canonical-name ordering and the description fallback: an ordinary
// activation's description wins when both provenances exist, and a
// preload-only entry uses the preload description.
func TestSkillInventorySummaries_SortedWithDescriptionFallback(t *testing.T) {
	t.Parallel()
	inventory := map[string]schema.SkillInventoryEntry{
		"z:ordinary": {Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-z"}},
		"a:both": {
			Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-a-ordinary"},
			Preload:  &schema.FrozenSkillPreload{Description: "opaque-a-preload"},
		},
		"m:preload": {Preload: &schema.FrozenSkillPreload{Description: "opaque-m-preload"}},
	}
	got := InventorySummaries(inventory)
	want := []schema.SkillInventorySummary{
		{Name: "a:both", Description: "opaque-a-ordinary", Availability: "ordinary+preload", HasOrdinary: true, HasPreload: true},
		{Name: "m:preload", Description: "opaque-m-preload", Availability: "preload", HasPreload: true},
		{Name: "z:ordinary", Description: "opaque-z", Availability: "ordinary", HasOrdinary: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("InventorySummaries = %+v, want %+v", got, want)
	}
	if names := InventoryNames(inventory); !slices.Equal(names, []string{"a:both", "m:preload", "z:ordinary"}) {
		t.Fatalf("InventoryNames = %v, want canonical order", names)
	}
}

// TestCompactContext_SchemaAcceptsNullArguments pins the two documented
// nullable arguments at the schema level. reload_skills' shape and the absence
// of a required note_to_self are pinned in
// TestSkillReloadSelection_CompactToolSchemaShape.
func TestCompactContext_SchemaAcceptsNullArguments(t *testing.T) {
	t.Parallel()

	props, ok := DefCompact().Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("compact_context properties = %T, want map[string]any", DefCompact().Parameters["properties"])
	}
	for _, key := range []string{"note_to_self", "compaction_instructions"} {
		prop, ok := props[key].(map[string]any)
		if !ok {
			t.Fatalf("compact_context missing %q; got properties %v", key, props)
		}
		types, ok := prop["type"].([]string)
		if !ok {
			t.Fatalf("%s type = %#v (%T), want a []string type list", key, prop["type"], prop["type"])
		}
		if !slices.Contains(types, "string") || !slices.Contains(types, "null") {
			t.Errorf("%s schema type %v, want string-or-null", key, types)
		}
	}
}

func TestPredictionMessage(t *testing.T) {
	t.Parallel()
	pinnedLight := PredictionMessage(false, LowPressurePredict-0.1, false)
	clearedLight := PredictionMessage(true, LowPressurePredict-0.1, false)
	if pinnedLight == "" || pinnedLight == clearedLight {
		t.Fatalf("pinned-light: %q, cleared-light: %q", pinnedLight, clearedLight)
	}
	pinnedLightFoldable := PredictionMessage(false, LowPressurePredict-0.1, true)
	wantSeam := PredictionMessage(false, LowPressurePredict+0.1, true)
	if pinnedLightFoldable != wantSeam || pinnedLightFoldable == pinnedLight {
		t.Fatalf("pinned-light-foldable: %q, want %q (diff from %q)", pinnedLightFoldable, wantSeam, pinnedLight)
	}
	clearedHeavy := PredictionMessage(true, LowPressurePredict+0.1, true)
	if clearedHeavy == "" || clearedHeavy == wantSeam || clearedHeavy == clearedLight {
		t.Fatalf("cleared-heavy: %q", clearedHeavy)
	}
}
