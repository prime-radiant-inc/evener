package repair

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// delegateOneOfParams mirrors the delegate tool schema built by
// DefDelegateWithSandbox on a host with a sandbox backend when the parent
// session runs sandbox mode off (RequireNonOffModeForNetwork): the oneOf
// constraint forbids pairing sandbox "off" with sandbox_net.
func delegateOneOfParams() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"task":        map[string]any{"type": "string"},
			"sandbox":     map[string]any{"type": "string", "enum": []string{"off", "read-only", "workspace-write", "restricted"}},
			"sandbox_net": map[string]any{"type": "boolean"},
		},
		"required": []any{"task"},
		"oneOf": []any{
			map[string]any{"not": map[string]any{"required": []string{"sandbox_net"}}},
			map[string]any{
				"required": []string{"sandbox", "sandbox_net"},
				"properties": map[string]any{
					"sandbox": map[string]any{"enum": []string{"read-only", "workspace-write", "restricted"}},
				},
			},
		},
	}
}

func delegateOneOfArgs() map[string]any {
	return map[string]any{
		"task":        "ping",
		"sandbox":     "off",
		"sandbox_net": true,
	}
}

// delegateOneOfSwappedParams is delegateOneOfParams with the two oneOf arms
// swapped — the positive arm first, the `not` arm second. This is the arm
// order issue #621 reports: the deepest first cause is now arm-internal
// (/oneOf/0/properties/sandbox/enum), so a caller that reads its last segment
// would attribute the failure to "enum" and render the top-level sandbox enum
// — which lists "off" as allowed — instead of the branch's narrowed enum.
func delegateOneOfSwappedParams() map[string]any {
	params := delegateOneOfParams()
	params["oneOf"] = []any{
		map[string]any{
			"required": []string{"sandbox", "sandbox_net"},
			"properties": map[string]any{
				"sandbox": map[string]any{"enum": []string{"read-only", "workspace-write", "restricted"}},
			},
		},
		map[string]any{"not": map[string]any{"required": []string{"sandbox_net"}}},
	}
	return params
}

func multipleMatchOneOfParams() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
		"oneOf": []any{
			map[string]any{"required": []any{"a"}},
			map[string]any{"required": []any{"a"}},
		},
	}
}

func TestBranchCombinator_Attribution(t *testing.T) {
	for kwLoc, want := range map[string]string{
		"oneOf/0/properties/sandbox/enum": "oneOf", // issue #621: arm-internal leaf
		"/oneOf/0/not":                    "oneOf", // issue #618 shape
		"/oneOf":                          "oneOf", // bare oneOf (multiple-match)
		"oneOf":                           "oneOf",
		"/oneOf/0/oneOf":                  "oneOf", // nested oneOf keeps outer enumeration
		"/$ref/oneOf/0/required":          "oneOf", // ref-wrapped oneOf
		"/oneOf/0/properties/opts/properties/status/enum": "oneOf", // attribution is location-based; branchCoversFailure decides rendering
		"/not":                             "not", // root-level not
		"not":                              "not",
		"/properties/x/not":                "", // nested/leaf keep their leaf keyword
		"/properties/opts/oneOf/0/type":    "",
		"/anyOf":                           "anyOf", // bare combinator: no arm matched
		"/anyOf/0":                         "anyOf", // an arm node
		"/anyOf/0/not":                     "anyOf", // the shape the Manager delegate produces
		"/anyOf/1/required":                "anyOf", // an arm's own required list
		"/anyOf/0/type":                    "",      // arm-internal leaf keeps its leaf keyword
		"/anyOf/1/additionalProperties":    "",
		"/properties/hub/anyOf/0/required": "", // nested combinator is not a root branch
		"/allOf/1/enum":                    "",
		"/properties/x/maxLength":          "",
		"/required":                        "",
		"":                                 "",
	} {
		if got := branchCombinator(kwLoc); got != want {
			t.Errorf("branchCombinator(%q) = %q, want %q", kwLoc, got, want)
		}
	}
}

// rootNotWithOneOfParams has a top-level oneOf the call SATISFIES and a
// top-level `not` the call violates.
func rootNotWithOneOfParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"type": "string"},
			"b": map[string]any{"type": "string"},
			"c": map[string]any{"type": "string"},
		},
		"required": []any{"a"},
		"oneOf":    []any{map[string]any{"required": []any{"a"}}, map[string]any{"required": []any{"b"}}},
		"not":      map[string]any{"required": []any{"c"}},
	}
}

func refWrappedOneOfParams() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
		"required":   []any{"a"},
		"$ref":       "#/$defs/rule",
		"$defs": map[string]any{"rule": map[string]any{"oneOf": []any{
			map[string]any{"required": []any{"zzz"}},
			map[string]any{"required": []any{"qqq"}},
		}}},
	}
}

func refWrappedWithSiblingOneOfParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"type": "string"},
			"b": map[string]any{"type": "string"},
		},
		"required": []any{"a"},
		"$ref":     "#/$defs/rule",
		"$defs": map[string]any{"rule": map[string]any{"oneOf": []any{
			map[string]any{"required": []any{"zzz"}},
		}}},
		"oneOf": []any{map[string]any{"required": []any{"a"}}, map[string]any{"required": []any{"b"}}},
	}
}

func armInternalTypeParams() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"x": map[string]any{"type": "string"}},
		"oneOf": []any{
			map[string]any{
				"required":   []any{"x"},
				"properties": map[string]any{"x": map[string]any{"type": "integer"}},
			},
		},
	}
}

func armEnumCaseParams(prop string, armRequires bool, nested bool) map[string]any {
	armEnum := []any{"a"}
	topEnum := []any{"a", "b"}
	armProp := map[string]any{"enum": armEnum}
	if nested {
		armProp = map[string]any{"properties": map[string]any{"status": map[string]any{"enum": armEnum}}}
	}
	arm := map[string]any{"properties": map[string]any{prop: armProp}}
	if armRequires {
		arm["required"] = []any{prop}
	}
	topProp := map[string]any{"type": "string", "enum": topEnum}
	if nested {
		topProp = map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"type": "string", "enum": topEnum}}}
	}
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{prop: topProp},
		"oneOf":      []any{arm},
	}
}

func refWrappedNotParams() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
		"required":   []any{"a"},
		"$ref":       "#/$defs/rule",
		"$defs":      map[string]any{"rule": map[string]any{"not": map[string]any{"required": []any{"a"}}}},
	}
}

func rootNotTwoNamesParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a": map[string]any{"type": "string"},
			"b": map[string]any{"type": "string"},
		},
		"not": map[string]any{"required": []any{"a", "b"}},
	}
}

func mixedRootNotParams() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"mode": map[string]any{"type": "string"}},
		"required":   []any{"mode"},
		"not": map[string]any{
			"required":   []any{"mode"},
			"properties": map[string]any{"mode": map[string]any{"enum": []any{"off"}}},
		},
	}
}

func armNotWithEnumParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"x": map[string]any{"type": "string", "enum": []any{"a", "b"}},
			"y": map[string]any{"type": "string"},
		},
		"oneOf": []any{
			map[string]any{
				"required":   []any{"x"},
				"properties": map[string]any{"x": map[string]any{"enum": []any{"a"}}},
				"not":        map[string]any{"required": []any{"y"}},
			},
		},
	}
}

func stricterLimitParams(refWrapped bool) map[string]any {
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{"x": map[string]any{"type": "string", "maxLength": 100}},
	}
	if refWrapped {
		params["required"] = []any{"x"}
		params["$ref"] = "#/$defs/rule"
		params["$defs"] = map[string]any{"rule": map[string]any{"properties": map[string]any{"x": map[string]any{"maxLength": 3}}}}
		return params
	}
	params["oneOf"] = []any{
		map[string]any{"required": []any{"x"}, "properties": map[string]any{"x": map[string]any{"maxLength": 3}}},
	}
	return params
}

func refWrappedPresentEnumParams() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"x": map[string]any{"type": "string", "enum": []any{"off", "a"}}},
		"required":   []any{"x"},
		"$ref":       "#/$defs/rule",
		"$defs": map[string]any{"rule": map[string]any{"oneOf": []any{
			map[string]any{
				"required":   []any{"x"},
				"properties": map[string]any{"x": map[string]any{"enum": []any{"a"}}},
			},
		}}},
	}
}

func TestExplainSchemaError_OneOfConstraintRows(t *testing.T) {
	runExplainRows(t, "probe_tool", []explainRow{
		{
			name:   "delegate positive arm first keeps branch enum",
			tool:   "delegate",
			params: delegateOneOfSwappedParams(),
			args:   delegateOneOfArgs(),
			field:  "sandbox",
			loc:    "/oneOf/0/properties/sandbox/enum",
			reject: []string{"is not one of the allowed values", `"off", "read-only"`},
			want: []string{
				"oneOf constraint",
				`"sandbox" must be one of "read-only", "workspace-write", "restricted"`,
				"sandbox_net",
			},
		},
		{
			name:   "delegate not arm does not report missing argument",
			tool:   "delegate",
			params: delegateOneOfParams(),
			args:   delegateOneOfArgs(),
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"arguments did not match the schema", "Required arguments: task"},
			want:   []string{"oneOf constraint", `"read-only"`, "sandbox_net"},
		},
		{
			name:   "multiple match names overmatch",
			params: multipleMatchOneOfParams(),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/oneOf",
			reject: []string{"Branch 0 requires", "Branch 1 requires", "Example:"},
			want:   []string{"matched more than one branch", "satisfy exactly one"},
		},
		{
			name: "nested oneOf no match keeps outer branches",
			params: fields(
				"type", "object",
				"oneOf", []any{
					fields("oneOf", []any{
						fields("required", []any{"a"}),
						fields("required", []any{"a"}),
					}),
					fields("required", []any{"b"}),
				},
			),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/oneOf/0/oneOf",
			reject: []string{"matched more than one branch", "Example:"},
			want:   []string{`send all of "b"`},
		},
		{
			name:   "nested not arm keeps valid example",
			tool:   "delegate",
			params: delegateOneOfParams(),
			args:   delegateOneOfArgs(),
			field:  "",
			loc:    "/oneOf/0/not",
			want:   []string{"oneOf constraint", "Example:"},
		},
		{
			name: "zero-match example is omitted",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string")),
				"required", []any{"a"},
				"oneOf", []any{
					fields("required", []any{"zzz"}),
					fields("required", []any{"qqq"}),
				},
			),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "two-match example is omitted",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string")),
				"required", []any{"a"},
				"oneOf", []any{
					fields("not", fields("required", []any{"extraA"})),
					fields("not", fields("required", []any{"extraB"})),
				},
			),
			args:   map[string]any{"a": "x", "extraA": true, "extraB": true},
			field:  "",
			loc:    "/oneOf/0/not",
			want:   []string{"oneOf constraint"},
			reject: []string{"Example:"},
		},
	})
}

func TestExplainSchemaError_BranchEnumValueRows(t *testing.T) {
	enumParams := func(prop string, rootProp map[string]any, enum any) map[string]any {
		return fields(
			"type", "object",
			"additionalProperties", false,
			"properties", fields(
				"task", fields("type", "string"),
				prop, rootProp,
			),
			"required", []any{"task"},
			"oneOf", []any{
				fields("not", fields("required", []any{prop})),
				fields("required", []any{prop}, "properties", fields(prop, fields("enum", enum))),
			},
		)
	}
	runExplainRows(t, "delegate", []explainRow{
		{
			name:   "integer enum values render bare",
			params: enumParams("n", fields("type", "integer"), []any{float64(1), float64(2), float64(3)}),
			args:   map[string]any{"task": "ping", "n": float64(5)},
			field:  "",
			loc:    "/oneOf/0/not",
			want:   []string{`"n" must be one of 1, 2, 3`},
		},
		{
			name:   "boolean enum values render bare",
			params: enumParams("flag", fields(), []any{true, false}),
			args:   map[string]any{"task": "ping", "flag": "true"},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{`"true", "false"`},
			want:   []string{`"flag" must be one of true, false`},
		},
		{
			name:   "typed int slice enum values render bare",
			params: enumParams("n", fields("type", "integer"), []int{1, 2, 3}),
			args:   map[string]any{"task": "ping", "n": 5},
			field:  "",
			loc:    "/oneOf/0/not",
			want:   []string{`"n" must be one of 1, 2, 3`},
		},
		{
			name:   "typed bool slice enum values render bare",
			params: enumParams("flag", fields(), []bool{true, false}),
			args:   map[string]any{"task": "ping", "flag": "true"},
			field:  "",
			loc:    "/oneOf/0/not",
			want:   []string{`"flag" must be one of true, false`},
		},
	})
}

func TestExplainSchemaError_RootNotConstraintRows(t *testing.T) {
	runExplainRows(t, "probe_tool", []explainRow{
		{
			name:   "root not does not borrow sibling oneOf",
			params: rootNotWithOneOfParams(),
			args:   map[string]any{"a": "x", "c": "y"},
			field:  "",
			loc:    "/not",
			reject: []string{"oneOf constraint", `send all of "a"`},
			want:   []string{`do not send "c"`},
		},
		{
			name:   "root not multiple names state conjunction",
			params: rootNotTwoNamesParams(),
			args:   map[string]any{"a": "x", "b": "y"},
			field:  "",
			loc:    "/not",
			reject: []string{`do not send "a"`, `do not send "b"`},
			want:   []string{`do not send all of "a", "b" together`},
		},
		{
			name:   "root not with value constraint stays generic",
			params: mixedRootNotParams(),
			args:   map[string]any{"mode": "off"},
			field:  "",
			loc:    "/not",
			reject: []string{"do not send", "Example:"},
			want:   []string{"arguments did not match the schema"},
		},
		{
			name: "root not omits example with sibling combinator",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string"), "b", fields("type", "string")),
				"required", []any{"a"},
				"oneOf", []any{fields("required", []any{"a"}), fields("required", []any{"b"})},
				"not", fields("required", []any{"a"}),
			),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/not",
			reject: []string{"Example:"},
			want:   []string{`do not send "a"`},
		},
		{
			name: "root not omits example that violates it",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string")),
				"required", []any{"a"},
				"not", fields("required", []any{"a"}),
			),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/not",
			reject: []string{"Example:"},
			want:   []string{`do not send "a"`},
		},
		{
			name: "root not omits example with sibling ref",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string")),
				"required", []any{"a"},
				"not", fields("required", []any{"c"}),
				"$ref", "#/$defs/rule",
				"$defs", fields("rule", fields("properties", fields("a", fields("minLength", 2)))),
			),
			args:   map[string]any{"a": "xx", "c": "x"},
			field:  "",
			loc:    "/not",
			reject: []string{"Example:"},
			want:   []string{`do not send "c"`},
		},
		{
			name: "root not omits example with constrained required property",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string", "enum", []any{"on"})),
				"required", []any{"a"},
				"not", fields("required", []any{"b"}),
			),
			args:   map[string]any{"a": "on", "b": "x"},
			field:  "",
			loc:    "/not",
			reject: []string{"Example:"},
			want:   []string{`do not send "b"`},
		},
	})
}

func TestExplainSchemaError_ReferenceAndPropertyConstraintRows(t *testing.T) {
	runExplainRows(t, "probe_tool", []explainRow{
		{
			name:   "ref-wrapped oneOf does not claim required",
			params: refWrappedOneOfParams(),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/$ref/oneOf/0/required",
			reject: []string{"Required arguments", "Example:"},
			want:   []string{"arguments did not match the schema"},
		},
		{
			name:   "ref-wrapped oneOf ignores sibling oneOf",
			params: refWrappedWithSiblingOneOfParams(),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/$ref/oneOf/0/required",
			reject: []string{"Branch 0 requires", "Branch 1 requires", "Example:"},
			want:   []string{"arguments did not match the schema"},
		},
		{
			name:   "ref-wrapped not omits example",
			params: refWrappedNotParams(),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/$ref/not",
			reject: []string{"Example:"},
			want:   []string{"arguments did not match the schema"},
		},
		{
			name: "ref-wrapped non-combinator avoids top-level required",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string"), "b", fields("type", "string")),
				"required", []any{"a"},
				"$ref", "#/$defs/rule",
				"$defs", fields("rule", fields("required", []any{"b"})),
			),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/$ref/required",
			reject: []string{"Required arguments", "Example:"},
			want:   []string{"arguments did not match the schema"},
		},
		{
			name: "property named properties keeps ref detection",
			params: fields(
				"type", "object",
				"properties", fields("properties", fields("type", "string", "maxLength", 100, "$ref", "#/$defs/t")),
				"required", []any{"properties"},
				"$defs", fields("t", fields("maxLength", 3)),
			),
			args:   map[string]any{"properties": "abcd"},
			field:  "properties",
			loc:    "/properties/properties/$ref/maxLength",
			reject: []string{"maxLength"},
			want:   []string{`argument "properties"`},
		},
		{
			name: "property named ref is not a reference",
			params: fields(
				"type", "object",
				"properties", fields("$ref", fields("type", "string", "enum", []any{"a"})),
				"required", []any{"$ref"},
			),
			args:  map[string]any{"$ref": "b"},
			field: "$ref",
			loc:   "/properties/$ref/enum",
			want:  []string{"is not one of the allowed values"},
		},
		{
			name: "property ref does not read top-level constraint",
			params: fields(
				"type", "object",
				"properties", fields("x", fields("type", "string", "maxLength", 100, "$ref", "#/$defs/t")),
				"required", []any{"x"},
				"$defs", fields("t", fields("maxLength", 3)),
			),
			args:   map[string]any{"x": "abcd"},
			field:  "x",
			loc:    "/properties/x/$ref/maxLength",
			reject: []string{"maxLength", "Example:"},
			want:   []string{`argument "x"`},
		},
		{
			name: "dynamic ref treated as reference",
			params: fields(
				"type", "object",
				"properties", fields("task", fields("$dynamicRef", "#task")),
				"required", []any{"task"},
				"$defs", fields("task", fields("$dynamicAnchor", "task", "type", "string", "minLength", 4)),
			),
			args:   map[string]any{"task": "abc"},
			field:  "task",
			loc:    "/properties/task/$dynamicRef/minLength",
			reject: []string{"minLength", "Example:"},
			want:   []string{`argument "task"`},
		},
		{
			name: "property ref omits example",
			params: fields(
				"type", "object",
				"properties", fields("mode", fields("$ref", "#/$defs/mode")),
				"required", []any{"mode"},
				"$defs", fields("mode", fields("enum", []any{"on"})),
			),
			args:   map[string]any{"mode": "off"},
			field:  "mode",
			loc:    "/properties/mode/$ref/enum",
			reject: []string{"Example:"},
			want:   []string{`argument "mode"`},
		},
		{
			name: "bare ref location stays generic",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string")),
				"required", []any{"a"},
				"$ref", "#/$defs/rule",
				"$defs", fields("rule", false),
			),
			args:   map[string]any{"a": "x"},
			field:  "",
			loc:    "/$ref",
			reject: []string{"Required arguments", "Example:"},
			want:   []string{"arguments did not match the schema"},
		},
		{
			name:   "ref-wrapped present enum stays generic",
			params: refWrappedPresentEnumParams(),
			args:   map[string]any{"x": "off"},
			field:  "x",
			loc:    "/$ref/oneOf/0/properties/x/enum",
			reject: []string{"is not one of the allowed values"},
			want:   []string{"arguments did not match the schema"},
		},
	})
}

func TestExplainSchemaError_ArmInternalConstraintRows(t *testing.T) {
	runExplainRows(t, "probe_tool", []explainRow{
		{
			name:   "arm internal type names the property",
			params: armInternalTypeParams(),
			args:   map[string]any{"x": "abc"},
			field:  "x",
			loc:    "/oneOf/0/properties/x/type",
			reject: []string{"Branch 0 requires"},
			want:   []string{`argument "x" has the wrong type or value`},
		},
		{
			name: "arm nested required names the property",
			params: fields(
				"type", "object",
				"properties", fields("opts", fields("type", "object", "properties", fields("x", fields("type", "string")))),
				"oneOf", []any{
					fields(
						"required", []any{"opts"},
						"properties", fields("opts", fields(
							"type", "object",
							"required", []any{"x"},
							"properties", fields("x", fields("type", "string")),
						)),
					),
				},
			),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/oneOf/0/properties/opts/required",
			reject: []string{"Branch 0 requires"},
			want:   []string{"opts"},
		},
		{
			name:   "arm enum deeper in arm falls through",
			params: armEnumCaseParams("opts", true, true),
			args:   map[string]any{"opts": map[string]any{"status": "b"}},
			field:  "opts/status",
			loc:    "/oneOf/0/properties/opts/properties/status/enum",
			reject: []string{"Branch 0 requires", "is not one of the allowed values"},
			want:   []string{"status"},
		},
		{
			name:   "arm enum non-required property falls through",
			params: armEnumCaseParams("x", false, false),
			args:   map[string]any{"x": "b"},
			field:  "x",
			loc:    "/oneOf/0/properties/x/enum",
			reject: []string{"Branch 0 requires", "is not one of the allowed values"},
			want:   []string{"x"},
		},
		{
			name:   "arm not renders failing enum",
			params: armNotWithEnumParams(),
			args:   map[string]any{"x": "b"},
			field:  "x",
			loc:    "/oneOf/0/properties/x/enum",
			want:   []string{`"x" must be one of "a"`, `do not send "y"`},
		},
		{
			name:   "arm not renders omitted required",
			params: armNotWithEnumParams(),
			args:   map[string]any{},
			field:  "",
			loc:    "/oneOf/0/required",
			want:   []string{`send all of "x"`, `do not send "y"`},
		},
		{
			name:   "arm stricter limit names the property",
			params: stricterLimitParams(false),
			args:   map[string]any{"x": "abcd"},
			field:  "x",
			loc:    "/oneOf/0/properties/x/maxLength",
			reject: []string{"maxLength"},
			want:   []string{`argument "x"`},
		},
		{
			name:   "ref-wrapped stricter limit stays generic",
			params: stricterLimitParams(true),
			args:   map[string]any{"x": "abcd"},
			field:  "x",
			loc:    "/$ref/properties/x/maxLength",
			reject: []string{"maxLength", "Required arguments"},
		},
		{
			name: "reference-bearing arm withholds example",
			params: fields(
				"type", "object",
				"properties", fields("a", fields("type", "string"), "b", fields("type", "boolean")),
				"required", []any{"a"},
				"$defs", fields("rule", fields("required", []any{"zzz"})),
				"oneOf", []any{
					fields("not", fields("required", []any{"b"})),
					fields("$ref", "#/$defs/rule", "required", []any{"c"}),
				},
			),
			args:   map[string]any{"a": "x", "b": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "enum in value-constrained not arm names the property",
			params: fields(
				"type", "object",
				"properties", fields(
					"x", fields("type", "string", "enum", []any{"a", "b"}),
					"y", fields("type", "string"),
				),
				"oneOf", []any{
					fields(
						"required", []any{"x"},
						"properties", fields("x", fields("enum", []any{"a"})),
						"not", fields(
							"required", []any{"y"},
							"properties", fields("y", fields("enum", []any{"z"})),
						),
					),
				},
			),
			args:     map[string]any{"x": "b"},
			field:    "x",
			loc:      "/oneOf/0/properties/x/enum",
			notExact: "probe_tool: arguments did not match the schema.",
			want:     []string{`argument "x"`},
		},
		{
			name: "arm nested item defect stays generic",
			params: fields(
				"type", "object",
				"properties", fields("xs", fields("type", "array", "items", fields("type", "string"))),
				"oneOf", []any{
					fields(
						"required", []any{"xs"},
						"properties", fields("xs", fields("type", "array", "items", fields("type", "integer"))),
					),
				},
			),
			args:  map[string]any{"xs": []any{"abc"}},
			field: "xs/0",
			loc:   "/oneOf/0/properties/xs/items/type",
			exact: "probe_tool: arguments did not match the schema.",
		},
		{
			name: "arm value-constrained not does not name required",
			params: fields(
				"type", "object",
				"properties", fields("x", fields("type", "string"), "mode", fields("type", "string")),
				"oneOf", []any{
					fields(
						"required", []any{"x"},
						"not", fields("properties", fields("mode", fields("enum", []any{"off"}))),
					),
				},
			),
			args:   map[string]any{"x": "a", "mode": "off"},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{`send all of "x"`},
		},
		{
			name: "branch fallback omits unchecked example",
			params: fields(
				"type", "object",
				"properties", fields("x", fields()),
				"oneOf", []any{
					fields(
						"required", []any{"x"},
						"properties", fields("x", fields("type", "string")),
					),
				},
			),
			args:   map[string]any{"x": 5},
			field:  "x",
			loc:    "/oneOf/0/properties/x/type",
			reject: []string{"Example:"},
			want:   []string{`argument "x" has the wrong type or value`},
		},
	})
}

func TestExplainSchemaError_OneOfGateRows(t *testing.T) {
	runExplainRows(t, "probe_tool", []explainRow{
		{
			name: "example omitted with sibling dynamic ref",
			params: rootGateParams(
				"task",
				"properties", fields("task", fields("type", "string")),
				"$dynamicRef", "#task",
				"$defs", fields("t", fields("$dynamicAnchor", "task", "type", "object")),
			),
			args:   map[string]any{"task": "abcd", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for dependencies",
			params: rootGateParams(
				"a",
				"properties", fields("a", fields("type", "string"), "other", fields("type", "string")),
				"dependencies", fields("a", []any{"b"}),
			),
			args:   map[string]any{"a": "x", "b": "y", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for contains",
			params: rootGateParams(
				"xs",
				"properties", fields(
					"xs", fields("type", "array", "contains", fields("type", "integer")),
					"other", fields("type", "string"),
				),
			),
			args:   map[string]any{"xs": []any{1}, "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for root pattern properties",
			params: rootGateParams(
				"task",
				"properties", fields("task", fields("type", "string"), "other", fields("type", "string")),
				"patternProperties", fields("^task$", fields("minLength", 4)),
			),
			args:   map[string]any{"task": "ping", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "unmodeled root minProperties omits example",
			params: rootGateParams(
				"a",
				"minProperties", 2,
				"properties", fields("a", fields("type", "string")),
			),
			args:   map[string]any{"a": "x", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "unmodeled root propertyNames omits example",
			params: rootGateParams(
				"a",
				"propertyNames", fields("pattern", "^[a-z]+$"),
				"properties", fields("a", fields("type", "string")),
			),
			args:   map[string]any{"a": "x", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "unmodeled root dependentRequired omits example",
			params: rootGateParams(
				"a",
				"properties", fields("a", fields("type", "string"), "b", fields("type", "string")),
				"dependentRequired", fields("a", []any{"b"}),
			),
			args:   map[string]any{"a": "x", "b": "y", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for ref-typed required property",
			params: rootGateParams(
				"mode",
				"properties", fields("mode", fields("$ref", "#/$defs/mode")),
				"$defs", fields("mode", fields("enum", []any{"on"})),
			),
			args:   map[string]any{"mode": "on", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for nested object property constraint",
			params: rootGateParams(
				"opts",
				"properties", fields("opts", fields(
					"type", "object",
					"required", []any{"status"},
					"properties", fields("status", fields("enum", []any{"a"})),
				)),
			),
			args:   map[string]any{"opts": map[string]any{"status": "a"}, "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "value-constrained not arm with required name is not judged",
			params: fields(
				"type", "object",
				"properties", fields("mode", fields("type", "string"), "extra", fields("type", "boolean")),
				"required", []any{"mode"},
				"oneOf", []any{
					fields("not", fields("required", []any{"mode"}, "properties", fields("mode", fields("enum", []any{"off"})))),
					fields("not", fields("required", []any{"extra"})),
				},
			),
			args:   map[string]any{"mode": "off", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "value-constrained not arm without required list is not judged",
			params: fields(
				"type", "object",
				"properties", fields("mode", fields("type", "string"), "extra", fields("type", "boolean")),
				"required", []any{"mode"},
				"oneOf", []any{
					fields("not", fields("properties", fields("mode", fields("enum", []any{"off"})))),
					fields("not", fields("required", []any{"extra"})),
				},
			),
			args:   map[string]any{"mode": "off", "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "deep nested required omits example",
			params: rootGateParams(
				"opts",
				"properties", fields("opts", fields(
					"type", "object",
					"required", []any{"inner"},
					"properties", fields("inner", fields(
						"type", "object",
						"required", []any{"id"},
						"properties", fields("id", fields("type", "string")),
					)),
				)),
			),
			args:   map[string]any{"opts": map[string]any{"inner": map[string]any{"id": "x"}}, "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "property minProperties omits example",
			params: rootGateParams(
				"opts",
				"properties", fields("opts", fields("type", "object", "minProperties", 1)),
			),
			args:   map[string]any{"opts": map[string]any{"a": 1}, "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "resolvable union renders example",
			params: rootGateParams(
				"n",
				"properties", fields("n", fields("type", []any{"integer", "null"})),
			),
			args:  map[string]any{"n": 3, "extra": true},
			field: "",
			loc:   "/oneOf/0/not",
			want:  []string{`Example: {"n": 0}`},
		},
		{
			name: "unresolvable union omits example",
			params: rootGateParams(
				"n",
				"properties", fields("n", fields("type", []any{"string", "integer"})),
			),
			args:   map[string]any{"n": 3, "extra": true},
			field:  "",
			loc:    "/oneOf/0/not",
			reject: []string{"Example:"},
		},
		{
			name: "null type present field renders placeholder",
			params: fields(
				"type", "object",
				"properties", fields("mode", fields("type", "null")),
				"required", []any{"mode"},
			),
			args:  map[string]any{"mode": "x"},
			field: "mode",
			loc:   "/properties/mode/type",
			want:  []string{`Example: {"mode": null}`},
		},
		{
			name: "null type on oneOf path keeps example",
			params: fields(
				"type", "object",
				"properties", fields("mode", fields("type", "null")),
				"required", []any{"mode"},
				"oneOf", []any{
					fields("not", fields("required", []any{"extra"})),
					fields("not", fields("required", []any{"mode"})),
				},
			),
			args:  map[string]any{"mode": nil, "extra": true},
			field: "",
			loc:   "/oneOf/0/not",
			want:  []string{`Example: {"mode": null}`},
		},
	})
}

// matchingBranchCount is the exactly-one check an Example must pass: the
// object an Example describes must satisfy one branch, not zero or several.
func TestMatchingBranchCount(t *testing.T) {
	branches := []any{
		map[string]any{"required": []any{"a"}},
		map[string]any{"required": []any{"a", "b"}},
	}
	if got := matchingBranchCount(branches, map[string]bool{"a": true}); got != 1 {
		t.Fatalf("matchingBranchCount({a}) = %d, want 1", got)
	}
	if got := matchingBranchCount(branches, map[string]bool{"a": true, "b": true}); got != 2 {
		t.Fatalf("matchingBranchCount({a,b}) = %d, want 2 (over-match)", got)
	}
	// A boolean true branch matches any instance; false matches none.
	withBool := []any{
		map[string]any{"required": []any{"a"}},
		true,
		false,
	}
	if got := matchingBranchCount(withBool, map[string]bool{"a": true}); got != 2 {
		t.Fatalf("matchingBranchCount with a boolean true branch = %d, want 2", got)
	}
}

// rationalMultiple decides exact decimal divisibility: a near-miss is not a
// multiple, and a value with no finite common decimal form is undecided.
func TestRationalMultiple(t *testing.T) {
	for _, tc := range []struct {
		name        string
		v, m        float64
		want        bool
		wantDecided bool
	}{
		{name: "exact", v: 7, m: 0.7, want: true, wantDecided: true},
		{name: "fractional exact", v: 1.4, m: 0.7, want: true, wantDecided: true},
		{name: "near miss", v: 1.0000000005, m: 1, want: false, wantDecided: true},
		{name: "large fractional", v: 1000000000000.5, m: 1, want: false, wantDecided: true},
		{name: "huge integral", v: 1e20, m: 1e19, want: true, wantDecided: true},
		{name: "huge non-multiple", v: 3e19, m: 7, want: false, wantDecided: true},
		{name: "not a multiple", v: 1, m: 0.7, want: false, wantDecided: true},
		{name: "tiny multiple", v: 1e-9, m: 1e-9, want: true, wantDecided: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, decided := rationalMultiple(tc.v, tc.m)
			if decided != tc.wantDecided {
				t.Fatalf("rationalMultiple(%v, %v) decided = %v, want %v", tc.v, tc.m, decided, tc.wantDecided)
			}
			if decided && got != tc.want {
				t.Fatalf("rationalMultiple(%v, %v) = %v, want %v", tc.v, tc.m, got, tc.want)
			}
		})
	}
}

// Seventeenth review, Medium 2: propertyNames constrains the property NAME, so
// a combinator nested under it must not resolve a value-scoped holder.
func TestEnclosingOneOfDeclinesPropertyNamesPath(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"opts": map[string]any{
				"type":          "object",
				"propertyNames": map[string]any{"oneOf": []any{map[string]any{"required": []any{"x"}}}},
			},
		},
	}
	if _, _, _, _, _, ok := enclosingOneOf(params, "properties/opts/propertyNames/oneOf/0/required", "opts/k"); ok {
		t.Fatalf("propertyNames path must not resolve a value-scoped holder")
	}
}

// snapMultiple's contract, stated independently of how the rounding is
// computed: with upward=false it returns the greatest multiple of m that is
// <= candidate, and with upward=true the least multiple of m that is >=
// candidate; ok is false when the decimal forms cannot be formed. The negative
// cases matter because an implementation that truncated toward zero would
// return -1 for -1.5 where the contract requires the floor, -2.
func TestSnapMultipleSemantics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		candidate float64
		m         float64
		upward    bool
		want      float64
	}{
		{name: "negative floors", candidate: -1.5, m: 1, upward: false, want: -2},
		{name: "negative half floors", candidate: -0.5, m: 1, upward: false, want: -1},
		{name: "negative two and a half floors", candidate: -2.5, m: 1, upward: false, want: -3},
		{name: "positive snaps down", candidate: 1.5, m: 1, upward: false, want: 1},
		{name: "on grid is unchanged below", candidate: 2, m: 1, upward: false, want: 2},
		{name: "negative ceils", candidate: -1.5, m: 1, upward: true, want: -1},
		{name: "positive ceils", candidate: 1.5, m: 1, upward: true, want: 2},
		{name: "on grid is unchanged above", candidate: 2, m: 1, upward: true, want: 2},
		{name: "fractional multiple floors", candidate: 1.0, m: 0.7, upward: false, want: 0.7},
		{name: "fractional multiple ceils", candidate: 1.0, m: 0.7, upward: true, want: 1.4},
		{name: "exact fractional multiple", candidate: 1.4, m: 0.7, upward: false, want: 1.4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := snapMultiple(tc.candidate, tc.m, tc.upward)
			if !ok {
				t.Fatalf("snapMultiple(%v, %v, upward=%v) ok = false, want true", tc.candidate, tc.m, tc.upward)
			}
			if math.Abs(got-tc.want) > 1e-12 {
				t.Fatalf("snapMultiple(%v, %v, upward=%v) = %v, want %v", tc.candidate, tc.m, tc.upward, got, tc.want)
			}
			// The contract also fixes the direction of the snap, independent
			// of the chosen multiple.
			if !tc.upward && got > tc.candidate+1e-12 {
				t.Fatalf("downward snap %v is above candidate %v", got, tc.candidate)
			}
			if tc.upward && got < tc.candidate-1e-12 {
				t.Fatalf("upward snap %v is below candidate %v", got, tc.candidate)
			}
		})
	}
}

// nestedOneOfParams is the issue #624 shape: a oneOf nested inside a property's
// schema (properties.opts.oneOf) rather than at the schema root.
func nestedOneOfParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"opts": map[string]any{
				"type": "object",
				"oneOf": []any{
					map[string]any{"required": []any{"x"}},
					map[string]any{"required": []any{"y"}},
				},
			},
		},
	}
}

func nestedOneOfArgs() map[string]any {
	return map[string]any{"opts": map[string]any{"z": 1}}
}

// Issue #624: a oneOf nested inside a property schema makes the deepest cause's
// instance location that property ("opts"), so the present-field path reported
// only the generic "wrong type or value" on the container. The failing
// keyword's location ("/properties/opts/oneOf/0/required") must be walked to
// the enclosing combinator and its branches rendered against the property
// path.
func TestExplainSchemaError_NestedOneOfNamesBranches(t *testing.T) {
	const loc = "properties/opts/oneOf/0/required"
	msg := ExplainSchemaError("my_tool", nestedOneOfParams(), nestedOneOfArgs(), "opts", loc)
	notMsg(t, msg, "wrong type or value", "nested oneOf explained as a wrong value (issue #624)")
	wantMsg(t, msg, "oneOf constraint", "message must name the oneOf constraint")
	for _, want := range []string{`"opts"`, `send all of "x"`, `send all of "y"`, `{"opts": {"x": "..."}}`} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message missing %q: %q", want, msg)
		}
	}
}

// A leading slash on the keyword location (the form offendingKeywordLocation
// produces before trimming) must resolve the same as its trimmed form.
func TestExplainSchemaError_NestedOneOfAcceptsLeadingSlash(t *testing.T) {
	msg := ExplainSchemaError("my_tool", nestedOneOfParams(), nestedOneOfArgs(), "opts", "/properties/opts/oneOf/0/required")
	wantMsg(t, msg, "oneOf constraint", "leading-slash keyword location was not resolved")
}

// A present field whose direct constraint fails must keep the generic
// wrong-value message even when its schema also carries an unrelated oneOf:
// the keyword location names no combinator, so nothing is attributed to it.
func TestExplainSchemaError_DirectConstraintWinsOverUnrelatedOneOf(t *testing.T) {
	params := nestedOneOfParams()
	optsSchema := params["properties"].(map[string]any)["opts"].(map[string]any)
	optsSchema["minProperties"] = 2
	msg := ExplainSchemaError("my_tool", params, map[string]any{"opts": map[string]any{}}, "opts", "properties/opts/minProperties")
	wantMsg(t, msg, "wrong type or value", "direct constraint should stay generic")
	notMsg(t, msg, "oneOf", "unrelated oneOf leaked into a direct-constraint failure")
}

// managerDelegateAnyOfParams mirrors the Manager-mode delegate schema the
// session composes for the hub branch: a root anyOf whose ordinary arm forbids
// `hub` and whose hub arm requires it while accepting a closed argument set.
// A call carrying hub plus an argument outside that set fails both arms, and
// the deepest cause is the ordinary arm's `not` at the root instance — the
// shape whose explanation used to claim the supplied prompt argument was
// missing.
func managerDelegateAnyOfParams() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"prompt":           map[string]any{"type": "string"},
			"hub":              map[string]any{"type": "object"},
			"name":             map[string]any{"type": "string"},
			"reasoning_effort": map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}},
		},
		"required": []string{"prompt"},
		"anyOf": []any{
			// The not keeps its explicit "type":"object" for the provider's
			// explicit-type contract; the arm's own object gate makes that
			// type non-discriminating, so the prohibition still renders.
			map[string]any{"type": "object", "not": map[string]any{"type": "object", "required": []string{"hub"}}},
			map[string]any{
				"type": "object", "required": []string{"hub"}, "additionalProperties": false,
				"properties": map[string]any{
					"hub":              map[string]any{"type": "object"},
					"prompt":           map[string]any{"type": "string"},
					"reasoning_effort": map[string]any{"type": "string", "enum": []string{"low", "medium", "high"}},
					"intent":           map[string]any{"type": "string"},
				},
			},
		},
	}
}

// An anyOf-branch failure carries no resolvable instance location, so the
// explainer used to fall back to the generic mismatch with the top-level
// required list — naming a prompt the call already supplied as the thing to
// send. The explanation must instead render the branch rules: the ordinary
// arm's prohibition and the hub arm's accepted-argument set, which is what
// makes the extra argument identifiable as the rejected one.
func TestExplainSchemaError_AnyOfBranchFailureDoesNotNameSuppliedRequired(t *testing.T) {
	args := map[string]any{
		"prompt":           "worker task",
		"hub":              map[string]any{"cwd": "/repo"},
		"name":             "worker-lane",
		"reasoning_effort": "high",
	}
	msg := ExplainSchemaError("delegate", managerDelegateAnyOfParams(), args, "", "/anyOf/0/not")
	notMsg(t, msg, "Required arguments: prompt", "anyOf failure misattributed to the supplied prompt argument")
	wantMsg(t, msg, "anyOf constraint", "message must name the anyOf constraint")
	wantMsg(t, msg, "Branch 0 requires", "message must render the ordinary arm's rule")
	wantMsg(t, msg, "Branch 1 requires", "message must render the hub arm's rule")
	wantMsg(t, msg, "reasoning_effort", "hub arm must name its accepted-argument set")
	wantMsg(t, msg, "intent", "hub arm's accepted set includes the shared intent parameter")
}

// The hub arm's accepted-argument set renders for any closed arm, naming the
// arguments that branch alone accepts — zz_marker is declared only on the arm,
// never required, so its presence pins the closed-set rendering rather than
// the required list.
func TestExplainSchemaError_ArmAcceptedSetRendersForClosedArms(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"anyOf": []any{
			map[string]any{"type": "object", "not": map[string]any{"type": "object", "required": []string{"hub"}}},
			map[string]any{
				"type": "object", "required": []string{"hub"}, "additionalProperties": false,
				"properties": map[string]any{
					"hub":       map[string]any{"type": "object"},
					"zz_marker": map[string]any{"type": "string"},
					"zz_second": map[string]any{"type": "string"},
				},
			},
		},
	}
	msg := ExplainSchemaError("probe_tool", params, map[string]any{"hub": map[string]any{}, "name": "x"}, "", "/anyOf/0/not")
	wantMsg(t, msg, "zz_marker", "closed arm must name its accepted arguments")
	wantMsg(t, msg, "zz_second", "closed arm must name every accepted argument")
}

// Only branch-structural anyOf locations are attributed to the combinator: an
// arm-internal leaf keeps its leaf keyword (the #622 rule for a root anyOf), so
// its enum still renders through the present-field path instead of being
// blanked by branch attribution.
func TestExplainSchemaError_AnyOfLeafKeepsLeafKeyword(t *testing.T) {
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{"hub": map[string]any{"type": "object"}, "sandbox": map[string]any{"type": "string", "enum": []any{"off", "read-only", "workspace-write", "restricted"}}},
		"required":   []any{"hub"},
		"anyOf": []any{
			map[string]any{"type": "object", "not": map[string]any{"type": "object", "required": []string{"hub"}}},
			map[string]any{
				"type": "object", "required": []any{"hub", "sandbox"}, "additionalProperties": false,
				"properties": map[string]any{
					"hub":     map[string]any{"type": "object"},
					"sandbox": map[string]any{"enum": []any{"read-only", "workspace-write", "restricted"}},
				},
			},
		},
	}
	msg := ExplainSchemaError("probe_tool", params, map[string]any{"hub": map[string]any{}, "sandbox": "off"}, "sandbox", "/anyOf/1/properties/sandbox/enum")
	// The branch's narrowed enum token appears only in the constraint
	// message; blanking the keyword by branch attribution would drop it.
	wantMsg(t, msg, "workspace-write", "arm-internal enum must keep its constraint message")
	wantMsg(t, msg, "sandbox", "message must name the offending property")
}

// The anyOf branch message's Example must match at least one arm: a Manager
// send shape whose two arms each demand properties the top-level required
// shape does not carry would otherwise coach a retry matching no branch.
func TestExplainSchemaError_AnyOfExampleMatchesABranchOrIsOmitted(t *testing.T) {
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{"to": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}},
		"required":   []any{"to"},
		"anyOf": []any{
			map[string]any{"type": "object", "required": []any{"message"}, "not": map[string]any{"anyOf": []any{
				map[string]any{"required": []any{"input_mode"}},
			}}},
			map[string]any{"type": "object", "required": []any{"to", "input_mode", "client_mutation_id", "expected_instance_id"}},
		},
	}
	// The arm-0 `not` with a nested anyOf is branch-structural, so the branch
	// prose renders; the example {"to": ...} satisfies neither arm and must be
	// withheld.
	msg := ExplainSchemaError("probe_tool", params, map[string]any{"to": "local:s", "content": "m", "input_mode": "start"}, "", "/anyOf/0/not")
	wantMsg(t, msg, "anyOf constraint", "message must name the anyOf constraint")
	notMsg(t, msg, `{"to"`, "example satisfied no anyOf arm and would coach a failing retry")
}

// An arm that carries its own oneOf/allOf/anyOf beside the clauses the branch
// renderer describes has a constraint the prose cannot name. The Manager
// delegate_send input arm has exactly that shape — its required list plus a
// sibling oneOf (message or input) plus a `not` — and a call that satisfies
// every required name but neither oneOf option must not be told "Branch 1
// requires: send all of <the four it already sent>, do not send
// max_wait_ms": every rendered clause would be satisfied while the actually
// missing requirement stays unnamed. The arm must be withheld so the caller
// gets the honest generic mismatch instead of confident misdirection.
func TestExplainSchemaError_ArmWithSiblingCombinatorIsWithheld(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"to":                   map[string]any{"type": "string"},
			"input_mode":           map[string]any{"type": "string"},
			"client_mutation_id":   map[string]any{"type": "string"},
			"expected_instance_id": map[string]any{"type": "string"},
			"message":              map[string]any{"type": "string"},
			"input":                map[string]any{"type": "array"},
		},
		"required": []any{"to"},
		"anyOf": []any{
			map[string]any{"type": "object", "required": []any{"message"}, "not": map[string]any{"type": "object", "anyOf": []any{
				map[string]any{"type": "object", "required": []any{"input_mode"}},
			}}},
			map[string]any{"type": "object", "required": []any{"to", "input_mode", "client_mutation_id", "expected_instance_id"},
				"oneOf": []any{
					map[string]any{"type": "object", "required": []any{"message"}},
					map[string]any{"type": "object", "required": []any{"input"}},
				},
				"not": map[string]any{"type": "object", "required": []any{"max_wait_ms"}}},
		},
	}
	// Every required name the arm-1 prose could list is supplied here; the
	// failure is the arm's own oneOf — neither message nor input was sent.
	args := map[string]any{"to": "local:s", "input_mode": "start", "client_mutation_id": "m1", "expected_instance_id": "i1"}
	for _, kwLoc := range []string{"/anyOf/1/oneOf", "/anyOf/1/required", "/anyOf/1"} {
		msg := ExplainSchemaError("delegate_send", params, args, "", kwLoc)
		notMsg(t, msg, "Branch 1 requires", "arm carrying a sibling oneOf must not present its satisfied clauses as the requirement (cause "+kwLoc+")")
		notMsg(t, msg, "Required arguments: to", "a supplied required argument must not be claimed missing (cause "+kwLoc+")")
	}
}

// wantMsg asserts msg contains want; desc names the expectation on failure.
func wantMsg(t *testing.T, msg, want, desc string) {
	t.Helper()
	if !strings.Contains(msg, want) {
		t.Fatalf("%s: %q", desc, msg)
	}
}

// notMsg asserts msg does not contain want; desc names the expectation on failure.
func notMsg(t *testing.T, msg, want, desc string) {
	t.Helper()
	if strings.Contains(msg, want) {
		t.Fatalf("%s: %q", desc, msg)
	}
}

// fields builds a string-keyed map from alternating key and value arguments.
func fields(entries ...any) map[string]any {
	if len(entries)%2 != 0 {
		panic("fields: odd argument count")
	}
	m := make(map[string]any, len(entries)/2)
	for i := 0; i < len(entries); i += 2 {
		m[entries[i].(string)] = entries[i+1]
	}
	return m
}

// explainRow describes one real validation failure rendered through
// ExplainSchemaError. field and loc are the validator's deepest cause and are
// written independently in the row so the test rejects a location no real
// validator produces for params and args.
type explainRow struct {
	name     string
	tool     string
	params   map[string]any
	args     map[string]any
	field    string
	loc      string
	want     []string
	reject   []string
	exact    string
	notExact string
}

// validatorDeepestCause mirrors offendingField and offendingKeywordLocation:
// marshal params the way the tool registry compiles a schema, validate args
// with the same Draft 2020-12 compiler, and descend through the first cause at
// each level to the deepest validation failure.
func validatorDeepestCause(t *testing.T, params, args map[string]any) (string, string) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	compiler.LoadURL = func(string) (io.ReadCloser, error) {
		return nil, errors.New("external schema references are not available")
	}
	if err := compiler.AddResource("mem://explain.json", strings.NewReader(string(raw))); err != nil {
		t.Fatalf("add schema resource: %v", err)
	}
	schema, err := compiler.Compile("mem://explain.json")
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	verr := schema.Validate(args)
	if verr == nil {
		t.Fatalf("schema accepts args %v; each row needs a validation failure", args)
	}
	var ve *jsonschema.ValidationError
	if !errors.As(verr, &ve) {
		t.Fatalf("validation returned non-schema error: %v", verr)
	}
	for len(ve.Causes) > 0 {
		ve = ve.Causes[0]
	}
	return strings.Trim(ve.InstanceLocation, "/"), ve.KeywordLocation
}

// exampleGateOneOf returns root oneOf arms that fail at /oneOf/0/not for an
// argument carrying an extra key, while the required-only example shape
// matches the first arm and violates the second. This reaches the root
// example gate through a real validator location.
func exampleGateOneOf(rootKey string) []any {
	return []any{
		fields("not", fields("required", []any{"extra"})),
		fields("not", fields("required", []any{rootKey})),
	}
}

// rootGateParams builds a root object schema that requires rootKey and uses
// exampleGateOneOf, layering extra keyword/value pairs onto it.
func rootGateParams(rootKey string, extra ...any) map[string]any {
	params := fields(
		"type", "object",
		"required", []any{rootKey},
		"oneOf", exampleGateOneOf(rootKey),
	)
	for i := 0; i < len(extra); i += 2 {
		params[extra[i].(string)] = extra[i+1]
	}
	return params
}

// runExplainRows runs each row against the real validator's deepest cause and
// checks the row's independently stated field, location, and message text.
func runExplainRows(t *testing.T, defaultTool string, rows []explainRow) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			field, loc := validatorDeepestCause(t, row.params, row.args)
			if field != row.field || loc != row.loc {
				t.Fatalf("validator deepest cause is field %q, location %q; row expects field %q, location %q",
					field, loc, row.field, row.loc)
			}
			tool := row.tool
			if tool == "" {
				tool = defaultTool
			}
			msg := ExplainSchemaError(tool, row.params, row.args, field, loc)
			if row.exact != "" && msg != row.exact {
				t.Fatalf("message = %q, want exactly %q", msg, row.exact)
			}
			if row.notExact != "" && msg == row.notExact {
				t.Fatalf("message degraded to %q", msg)
			}
			for _, want := range row.want {
				wantMsg(t, msg, want, "message missing expected text")
			}
			for _, reject := range row.reject {
				notMsg(t, msg, reject, "message contains rejected text")
			}
		})
	}
}

// nestedEnumBranchParams nests a oneOf inside `opts` whose first branch
// narrows the enum on a property that the enclosing schema also declares with a
// broader enum. A branch failure must surface the conditional rule, not the
// enclosing schema's broader limit (issue #624 review, finding 1).
func nestedEnumBranchParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"opts": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"a": map[string]any{"type": "string", "enum": []any{"x", "y"}},
				},
				"oneOf": []any{
					map[string]any{
						"required":   []any{"a"},
						"properties": map[string]any{"a": map[string]any{"enum": []any{"x"}}},
					},
					map[string]any{"required": []any{"b"}},
				},
			},
		},
	}
}

func nestedDeepBranchParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"opts": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"a": map[string]any{"type": "integer"},
				},
				"oneOf": []any{
					map[string]any{
						"required":   []any{"a"},
						"properties": map[string]any{"a": map[string]any{"minimum": 5}},
					},
					map[string]any{"required": []any{"b"}},
				},
			},
		},
	}
}

func nestedItemOneOfParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"opts": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"oneOf": []any{
						map[string]any{"required": []any{"x"}},
						map[string]any{"required": []any{"y"}},
					},
				},
			},
		},
	}
}

func nestedPointerParams() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"a/b": map[string]any{
				"type": "object",
				"oneOf": []any{
					map[string]any{"required": []any{"x"}},
					map[string]any{"required": []any{"y"}},
				},
			},
		},
	}
}

func optsOneOfParams(holder map[string]any, arms ...any) map[string]any {
	opts := map[string]any{"type": "object", "oneOf": arms}
	maps.Copy(opts, holder)
	return map[string]any{"type": "object", "properties": map[string]any{"opts": opts}}
}

func TestExplainSchemaError_NestedBranchTableRows(t *testing.T) {
	runExplainRows(t, "my_tool", []explainRow{
		{
			name:   "branch-narrowed enum wins over enclosing enum",
			params: nestedEnumBranchParams(),
			args:   map[string]any{"opts": map[string]any{"a": "y"}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/enum",
			want:   []string{"oneOf constraint", `argument "opts"`, `"a" must be one of "x"`},
			reject: []string{`allowed values: "x", "y"`},
		},
		{
			name:   "nested branch failure scoped to combinator container",
			params: nestedDeepBranchParams(),
			args:   map[string]any{"opts": map[string]any{"a": 1}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/minimum",
			want:   []string{`argument "opts"`, `Example: {"opts": {"a": 5}}`},
			reject: []string{`"opts.a"`},
		},
		{
			name:   "nested oneOf in array item",
			params: nestedItemOneOfParams(),
			args:   map[string]any{"opts": []any{map[string]any{"z": 1}}},
			field:  "opts/0",
			loc:    "/properties/opts/items/oneOf/0/required",
			want:   []string{"oneOf constraint", `argument "opts[0]"`, `Example: {"opts": [{"x": "..."}]}`},
			reject: []string{"missing required argument", `{"opts[0]"`},
		},
		{
			name:   "nested oneOf decodes slash pointer escape",
			params: nestedPointerParams(),
			args:   map[string]any{"a/b": map[string]any{"z": 1}},
			field:  "a~1b",
			loc:    "/properties/a~1b/oneOf/0/required",
			want:   []string{"oneOf constraint", `argument "a/b"`},
		},
		{
			name: "nested oneOf decodes tilde pointer escape",
			params: fields("type", "object", "properties", fields("a~b", fields("type", "object", "oneOf", []any{
				fields("required", []any{"x"}), fields("required", []any{"y"}),
			}))),
			args:  map[string]any{"a~b": map[string]any{"z": 1}},
			field: "a~0b",
			loc:   "/properties/a~0b/oneOf/0/required",
			want:  []string{"oneOf constraint", `argument "a~b"`},
		},
		{
			name:   "nested oneOf over-match",
			params: optsOneOfParams(nil, fields("required", []any{"a"}), fields("required", []any{"a"})),
			args:   map[string]any{"opts": map[string]any{"a": "x"}},
			field:  "opts",
			loc:    "/properties/opts/oneOf",
			want:   []string{`argument "opts" matched more than one branch`, "satisfy exactly one"},
			reject: []string{"Branch 0 requires", "Branch 1 requires", "Example:"},
		},
		{
			name: "nested oneOf over-match under root branch",
			params: fields("type", "object", "oneOf", []any{
				fields("properties", fields("opts", fields("oneOf", []any{
					fields("required", []any{"a"}), fields("required", []any{"a"}),
				}))),
				fields("required", []any{"b"}),
			}),
			args:   map[string]any{"opts": map[string]any{"a": "x"}},
			field:  "opts",
			loc:    "/oneOf/0/properties/opts/oneOf",
			want:   []string{`argument "opts" matched more than one branch`},
			reject: []string{"Branch 1 requires", "Example:"},
		},
		{
			name: "nested oneOf inside root branch",
			params: fields("type", "object", "oneOf", []any{
				fields("properties", fields("opts", fields("type", "object", "oneOf", []any{
					fields("required", []any{"x"}), fields("required", []any{"y"}),
				}))),
				fields("required", []any{"b"}),
			}),
			args:  map[string]any{"opts": map[string]any{"z": 1}},
			field: "opts",
			loc:   "/oneOf/0/properties/opts/oneOf/0/required",
			want:  []string{"oneOf constraint", `argument "opts"`, `send all of "x"`, `send all of "y"`},
		},
		{
			name:   "nested branch example honors branch enum",
			params: nestedEnumBranchParams(),
			args:   map[string]any{"opts": map[string]any{"a": "y"}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/enum",
			want:   []string{`Example: {"opts": {"a": "x"}}`},
		},
		{
			name: "nested branch example honors const",
			params: optsOneOfParams(nil,
				fields("required", []any{"a"}, "properties", fields("a", fields("const", 7))),
				fields("required", []any{"b"})),
			args:  map[string]any{"opts": map[string]any{"a": 1}},
			field: "opts/a",
			loc:   "/properties/opts/oneOf/0/properties/a/const",
			want:  []string{`Example: {"opts": {"a": 7}}`},
		},
		{
			name: "nested branch example omitted when unbuildable",
			params: optsOneOfParams(nil, fields("required", []any{"a"}, "properties", fields("a",
				fields("type", "string", "pattern", "^[0-9]+$")))),
			args:   map[string]any{"opts": map[string]any{"a": "z"}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/pattern",
			want:   []string{"oneOf constraint"},
			reject: []string{"Example:"},
		},
		{
			name: "nested branch required failure omits example",
			params: optsOneOfParams(nil, fields("required", []any{"a"}, "properties", fields("a",
				fields("type", "string", "pattern", "^[0-9]+$")))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			want:   []string{"oneOf constraint"},
			reject: []string{"Example:"},
		},
		{
			name: "numeric property name stays object key",
			params: fields("type", "object", "properties", fields("0", fields("type", "object", "oneOf", []any{
				fields("required", []any{"x"}), fields("required", []any{"y"}),
			}))),
			args:   map[string]any{"0": map[string]any{"z": 1}},
			field:  "0",
			loc:    "/properties/0/oneOf/0/required",
			want:   []string{`argument "0"`, `Example: {"0": {"x": "..."}}`},
			reject: []string{`argument "[0]"`},
		},
	})
}

func TestExplainSchemaError_ExampleConstraintTableRows(t *testing.T) {
	runExplainRows(t, "my_tool", []explainRow{
		{
			name: "enum example honors sibling numeric bound",
			params: optsOneOfParams(nil,
				fields("required", []any{"a"}, "properties", fields("a",
					fields("type", "integer", "enum", []any{float64(1), float64(10)}, "minimum", 5))),
				fields("required", []any{"b"})),
			args:   map[string]any{"opts": map[string]any{"a": 7}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/enum",
			want:   []string{`Example: {"opts": {"a": 10}}`},
			reject: []string{`Example: {"opts": {"a": 1}}`},
		},
		{
			name: "enum example omitted when no candidate valid",
			params: optsOneOfParams(nil,
				fields("required", []any{"a"}, "properties", fields("a",
					fields("type", "integer", "enum", []any{float64(1), float64(2)}, "minimum", 5))),
				fields("required", []any{"b"}, "properties", fields("b",
					fields("type", "string", "pattern", "^x$")))),
			args:   map[string]any{"opts": map[string]any{"a": 7}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/enum",
			reject: []string{"Example:"},
		},
		{
			name: "numeric example preserves fractional minimum",
			params: optsOneOfParams(nil, fields("required", []any{"n"},
				"properties", fields("n", fields("type", "number", "minimum", 0.5)))),
			args:  map[string]any{"opts": map[string]any{"n": 0}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/minimum",
			want:  []string{`Example: {"opts": {"n": 0.5}}`},
		},
		{
			name: "integer example ceils fractional minimum",
			params: optsOneOfParams(nil, fields("required", []any{"n"},
				"properties", fields("n", fields("type", "integer", "minimum", 0.5)))),
			args:  map[string]any{"opts": map[string]any{"n": 0}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/minimum",
			want:  []string{`Example: {"opts": {"n": 1}}`},
		},
		{
			name: "example uses cross-schema enum intersection",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("enum", []any{float64(1), float64(3)}))),
				fields("required", []any{"a"}, "properties", fields("a",
					fields("enum", []any{float64(1), float64(2), float64(3)}, "minimum", 2)))),
			args:   map[string]any{"opts": map[string]any{"a": 1}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/minimum",
			want:   []string{`Example: {"opts": {"a": 3}}`},
			reject: []string{`Example: {"opts": {"a": 2}}`},
		},
		{
			name: "example omits const rejected by other enum",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("enum", []any{float64(1), float64(3)}))),
				fields("required", []any{"a"}, "properties", fields("a", fields("const", float64(5))))),
			args:   map[string]any{"opts": map[string]any{"a": 1}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/const",
			reject: []string{"Example:"},
		},
		{
			name: "example snaps to sub-tolerance multiple",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "number", "minimum", 5e-10, "multipleOf", 1e-9))),
				fields("required", []any{"n"})),
			args:  map[string]any{"opts": map[string]any{}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"n": 0.000000001}}`},
		},
		{
			name: "example includes holder required properties",
			params: optsOneOfParams(
				fields("required", []any{"mode"}, "properties", fields(
					"mode", fields("type", "string"),
					"a", fields("type", "integer"),
					"b", fields("type", "integer"),
				)),
				fields("required", []any{"a"}), fields("required", []any{"b"})),
			args:  map[string]any{"opts": map[string]any{"mode": "m"}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"a": 0, "mode": "..."}}`},
		},
		{
			name: "example renders null type",
			params: optsOneOfParams(nil, fields("required", []any{"n"},
				"properties", fields("n", fields("type", "null")))),
			args:  map[string]any{"opts": map[string]any{"n": "x"}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/type",
			want:  []string{`Example: {"opts": {"n": null}}`},
		},
		{
			name: "example renders nullable union",
			params: optsOneOfParams(nil, fields("required", []any{"n"},
				"properties", fields("n", fields("type", []any{"integer", "null"})))),
			args:  map[string]any{"opts": map[string]any{"n": "x"}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/type",
			want:  []string{`Example: {"opts": {"n": 0}}`},
		},
		{
			name: "example omitted for ambiguous union type",
			params: optsOneOfParams(nil, fields("required", []any{"n"},
				"properties", fields("n", fields("type", []any{"integer", "number"})))),
			args:   map[string]any{"opts": map[string]any{"n": "x"}},
			field:  "opts/n",
			loc:    "/properties/opts/oneOf/0/properties/n/type",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted on holder branch type conflict",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "string"))),
				fields("required", []any{"n"}, "properties", fields("n", fields("type", "integer")))),
			args:   map[string]any{"opts": map[string]any{"n": "s"}},
			field:  "opts/n",
			loc:    "/properties/opts/oneOf/0/properties/n/type",
			reject: []string{"Example:"},
		},
		{
			name: "example prefers integer when either schema requires it",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "integer"))),
				fields("required", []any{"n"}, "properties", fields("n",
					fields("type", "number", "minimum", 0.5)))),
			args:  map[string]any{"opts": map[string]any{"n": 0}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/minimum",
			want:  []string{`Example: {"opts": {"n": 1}}`},
		},
		{
			name: "integer example stays integral with fractional multiple",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "integer", "minimum", 1, "multipleOf", 0.7)))),
			args:   map[string]any{"opts": map[string]any{"n": 1}},
			field:  "opts/n",
			loc:    "/properties/opts/oneOf/0/properties/n/multipleOf",
			want:   []string{`Example: {"opts": {"n": 7}}`},
			reject: []string{`Example: {"opts": {"n": 1.4}}`},
		},
	})
}

func TestExplainSchemaError_ExampleObjectTableRows(t *testing.T) {
	runExplainRows(t, "my_tool", []explainRow{
		{
			name: "example omitted when minProperties unmet",
			params: optsOneOfParams(
				fields("minProperties", 2, "properties", fields("a", fields("type", "integer"))),
				fields("required", []any{"a"})),
			args:   map[string]any{"opts": map[string]any{"x": 1, "y": 2}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted when additionalProperties forbid",
			params: optsOneOfParams(fields("additionalProperties", false),
				fields("required", []any{"extra"}, "properties", fields("extra", fields("type", "integer")))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted on unevaluable allOf branch",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("type", "integer"))),
				fields("required", []any{"a"}, "allOf", []any{fields("required", []any{"z"})})),
			args:   map[string]any{"opts": map[string]any{"z": 1}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "property type failure beside not sibling omits example",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("type", "string"))),
				fields("required", []any{"a"}, "not", fields("required", []any{"z"}),
					"properties", fields("a", fields("type", "integer")))),
			args:   map[string]any{"opts": map[string]any{"a": "bad"}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/type",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted on unevaluable not branch",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("type", "integer"))),
				fields("required", []any{"a"}, "not", fields("required", []any{"z"}))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			want:   []string{"oneOf constraint", `send all of "a"`},
			reject: []string{"Example:"},
		},
		{
			name: "example omitted on schema-valued additionalProperties branch",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("type", "integer"))),
				fields("required", []any{"a"}, "additionalProperties", fields("type", "integer"))),
			args:   map[string]any{"opts": map[string]any{"a": 1, "extra": "bad"}},
			field:  "opts/extra",
			loc:    "/properties/opts/oneOf/0/additionalProperties/type",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for nested object requirement",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("type", "object", "required", []any{"x"}))),
				fields("required", []any{"a"})),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example rejects near multiple candidate",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("enum", []any{1.0000000005}))),
				fields("required", []any{"n"}, "properties", fields("n",
					fields("enum", []any{1.0000000005}, "multipleOf", 1)))),
			args:   map[string]any{"opts": map[string]any{"n": 1.0000000005}},
			field:  "opts/n",
			loc:    "/properties/opts/oneOf/0/properties/n/multipleOf",
			reject: []string{"Example:"},
		},
		{
			name: "example rejects large fractional multiple",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("enum", []any{1000000000000.5}))),
				fields("required", []any{"n"}, "properties", fields("n",
					fields("enum", []any{1000000000000.5}, "multipleOf", 1)))),
			args:   map[string]any{"opts": map[string]any{"n": 1000000000000.5}},
			field:  "opts/n",
			loc:    "/properties/opts/oneOf/0/properties/n/multipleOf",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted when holder type rejects object",
			params: optsOneOfParams(fields("type", "array"),
				fields("type", "object", "required", []any{"a"})),
			args:   map[string]any{"opts": []any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/type",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted on unevaluatedProperties",
			params: optsOneOfParams(
				fields("unevaluatedProperties", false, "properties", fields("a", fields("type", "integer"))),
				fields("required", []any{"a"})),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "upper bound only snaps downward",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "integer", "maximum", 5, "multipleOf", 2)))),
			args:  map[string]any{"opts": map[string]any{"n": 1}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/multipleOf",
			want:  []string{`Example: {"opts": {"n": 4}}`},
		},
		{
			name: "example omitted for branch empty enum",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "string"))),
				fields("required", []any{"n"}, "properties", fields("n", fields("enum", []any{})))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for holder empty enum",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("enum", []any{}))),
				fields("required", []any{"n"}, "properties", fields("n", fields("type", "string")))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "empty enum in sibling arm does not suppress example",
			params: optsOneOfParams(
				fields("properties", fields("a", fields("type", "string"), "b", fields("type", "string"))),
				fields("required", []any{"a"}, "properties", fields("a", fields("enum", []any{}))),
				fields("required", []any{"b"})),
			args:  map[string]any{"opts": map[string]any{}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"b": "..."}}`},
		},
		{
			name: "object const candidate validated against required",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "object", "required", []any{"x"}))),
				fields("required", []any{"n"}, "properties", fields("n", fields("const", map[string]any{})))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for false property schema",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "string"))),
				fields("required", []any{"n"}, "properties", fields("n", false))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "true property schema still yields example",
			params: optsOneOfParams(nil,
				fields("required", []any{"n"}, "properties", fields("n", true))),
			args:  map[string]any{"opts": map[string]any{}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"n": "..."}}`},
		},
		{
			name: "example rejects array candidate with unevaluatedItems",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("const", []any{float64(1)}, "unevaluatedItems", false)))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "snapping is decimal exact",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "number", "minimum", 0.3, "multipleOf", 0.1)))),
			args:  map[string]any{"opts": map[string]any{}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"n": 0.3}}`},
		},
	})
}

func TestExplainSchemaError_ExampleAncestorTableRows(t *testing.T) {
	optsArms := []any{fields("required", []any{"x"}), fields("required", []any{"y"})}
	runExplainRows(t, "my_tool", []explainRow{
		{
			name: "example includes root required fields",
			params: fields("type", "object", "required", []any{"task", "opts"}, "properties", fields(
				"task", fields("type", "string"),
				"opts", fields("type", "object", "oneOf", optsArms),
			)),
			args:  map[string]any{"task": "t", "opts": map[string]any{"z": 1}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"x": "..."}, "task": "..."}`},
		},
		{
			name: "example omitted when array cardinality unsatisfiable",
			params: fields("type", "object", "properties", fields("opts", fields(
				"type", "array", "minItems", 2,
				"items", fields("type", "object", "oneOf", optsArms),
			))),
			args:   map[string]any{"opts": []any{map[string]any{"z": 1}, map[string]any{"z": 2}}},
			field:  "opts/0",
			loc:    "/properties/opts/items/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "root required fields use constraint-aware values",
			params: fields("type", "object", "required", []any{"task", "count", "opts"}, "properties", fields(
				"task", fields("const", "run"),
				"count", fields("type", "integer", "minimum", 1),
				"opts", fields("type", "object", "oneOf", optsArms),
			)),
			args:  map[string]any{"task": "run", "count": 1, "opts": map[string]any{"z": 1}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`"task": "run"`, `"count": 1`},
		},
		{
			name: "intermediate ancestor required sibling filled",
			params: fields("type", "object", "required", []any{"request"}, "properties", fields(
				"request", fields("type", "object", "required", []any{"task", "opts"}, "properties", fields(
					"task", fields("const", "run"),
					"opts", fields("type", "object", "oneOf", optsArms),
				)),
			)),
			args:  map[string]any{"request": map[string]any{"task": "run", "opts": map[string]any{"z": 1}}},
			field: "request/opts",
			loc:   "/properties/request/properties/opts/oneOf/0/required",
			want:  []string{`"request": {"opts": {"x": "..."}, "task": "run"}`},
		},
		{
			name: "typed const candidate validated recursively",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("required", []any{"x"}))),
				fields("required", []any{"n"}, "properties", fields("n",
					fields("const", map[string]string{})))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "typed const candidate accepted when valid",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "object", "required", []any{"x"}))),
				fields("required", []any{"n"}, "properties", fields("n",
					fields("const", map[string]string{"x": "ok"})))),
			args:  map[string]any{"opts": map[string]any{}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"n": {"x":"ok"}}}`},
		},
		{
			name: "typed byte slice encoding mismatch omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("const", []byte{1}, "type", "array")))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "typed nil map encoding mismatch omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("const", map[string]string(nil), "type", "object")))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted when ancestor minProperties unmet",
			params: fields("type", "object", "minProperties", 2, "properties", fields(
				"opts", fields("type", "object", "oneOf", optsArms),
			)),
			args:   map[string]any{"opts": map[string]any{"z": 1}, "task": "t"},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example satisfies enclosing root oneOf branch",
			params: fields("type", "object", "oneOf", []any{
				fields("required", []any{"task", "opts"}, "properties", fields(
					"task", fields("const", "run"),
					"opts", fields("type", "object", "oneOf", optsArms),
				)),
				fields("required", []any{"alt"}),
			}),
			args:  map[string]any{"task": "run", "opts": map[string]any{"z": 1}},
			field: "opts",
			loc:   "/oneOf/0/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"x": "..."}, "task": "run"}`},
		},
		{
			name: "large integer candidate with numeric constraint omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "integer", "const", int64(1)<<53+1, "multipleOf", 2)))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example merges root and branch property constraints",
			params: fields("type", "object",
				"properties", fields("task", fields("type", "string")),
				"oneOf", []any{
					fields("required", []any{"task", "opts"}, "properties", fields(
						"task", fields("const", "run"),
						"opts", fields("type", "object", "oneOf", optsArms),
					)),
					fields("required", []any{"alt"}),
				}),
			args:  map[string]any{"task": "run", "opts": map[string]any{"z": 1}},
			field: "opts",
			loc:   "/oneOf/0/properties/opts/oneOf/0/required",
			want:  []string{`"task": "run"`},
		},
		{
			name: "nested typed container encoding mismatch omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("const", map[string]any{"data": []byte{1}}, "type", "object")))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted when repair over-matches root oneOf",
			params: fields("type", "object", "oneOf", []any{
				fields("required", []any{"task", "opts"}, "properties", fields(
					"task", fields("const", "run"),
					"opts", fields("type", "object", "oneOf", optsArms),
				)),
				fields("required", []any{"task"}, "properties", fields(
					"opts", fields("type", "object", "required", []any{"x"}))),
			}),
			args:   map[string]any{"task": "run", "opts": map[string]any{"z": 1}},
			field:  "opts",
			loc:    "/oneOf/0/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "typed nil container not conflated with empty",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("const", map[string]any{"data": []any(nil)}))),
				fields("required", []any{"n"}, "properties", fields("n",
					fields("enum", []any{map[string]any{"data": []any{}}})))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted when terminal property overlaps",
			params: fields("type", "object",
				"properties", fields("opts", fields("type", "object", "required", []any{"z"})),
				"oneOf", []any{
					fields("required", []any{"task", "opts"}, "properties", fields(
						"task", fields("const", "run"),
						"opts", fields("type", "object", "oneOf", optsArms),
					)),
					fields("required", []any{"alt"}),
				}),
			args:   map[string]any{"task": "run", "opts": map[string]any{"z": 1}},
			field:  "opts",
			loc:    "/oneOf/0/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
	})
}

func TestExplainSchemaError_ConditionalAndBoundTableRows(t *testing.T) {
	runExplainRows(t, "my_tool", []explainRow{
		{
			name: "example omitted for array-level enum",
			params: fields("type", "object", "properties", fields("opts", fields(
				"type", "array",
				"enum", []any{[]any{map[string]any{"z": 1}}},
				"items", fields("type", "object", "oneOf", []any{
					fields("required", []any{"x"}), fields("required", []any{"y"}),
				}),
			))),
			args:   map[string]any{"opts": []any{map[string]any{"z": 1}}},
			field:  "opts/0",
			loc:    "/properties/opts/items/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "int32 candidate with multipleOf validated",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("enum", []any{int32(3)}, "multipleOf", 2)))),
			args:   map[string]any{"opts": map[string]any{"n": 3}},
			field:  "opts/n",
			loc:    "/properties/opts/oneOf/0/properties/n/multipleOf",
			reject: []string{"Example:"},
		},
		{
			name: "large integer const enum compared exactly",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("const", uint64(1)<<53+1, "enum", []any{uint64(1) << 53})))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "example omitted for conditional property schema",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "string", "if", fields("const", "..."), "then", fields("minLength", 4))))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "mixed integer float compared exactly",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("enum", []any{float64(1 << 53)}))),
				fields("required", []any{"n"}, "properties", fields("n",
					fields("const", uint64(1)<<53+1)))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "conditional numeric property omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "number", "if", fields("maximum", 0), "then", fields("minimum", 5))))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "conditional array candidate omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "array", "const", []any{float64(1)},
					"if", fields("minItems", 1), "then", fields("minItems", 3))))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "conditional array ancestor omitted",
			params: fields("type", "object", "properties", fields("opts", fields(
				"type", "array",
				"if", fields("minItems", 1), "then", fields("minItems", 3),
				"items", fields("type", "object", "oneOf", []any{
					fields("required", []any{"x"}), fields("required", []any{"y"}),
				}),
			))),
			args: map[string]any{"opts": []any{
				map[string]any{"z": 1}, map[string]any{"z": 2}, map[string]any{"z": 3},
			}},
			field:  "opts/0",
			loc:    "/properties/opts/items/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "inexact float bound omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "number", "minimum", float32(0.1), "maximum", float32(0.1))))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "huge bound snap omitted",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "integer", "minimum", 1e20, "multipleOf", 2)))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
	})
}

func TestExplainSchemaError_TraversedCombinatorTableRows(t *testing.T) {
	runExplainRows(t, "my_tool", []explainRow{
		{
			name: "nested oneOf behind anyOf explained and example omitted",
			params: fields("type", "object", "properties", fields("opts", fields(
				"type", "object",
				"anyOf", []any{
					fields("properties", fields("sub", fields("type", "object", "oneOf", []any{
						fields("required", []any{"x"}), fields("required", []any{"y"}),
					}))),
					fields("required", []any{"alt"}),
				},
			))),
			args:   map[string]any{"opts": map[string]any{"sub": map[string]any{"z": 1}}},
			field:  "opts/sub",
			loc:    "/properties/opts/anyOf/0/properties/sub/oneOf/0/required",
			want:   []string{"oneOf constraint", `argument "opts.sub"`, `send all of "x"`, `send all of "y"`},
			reject: []string{"Example:"},
		},
		{
			name: "nested oneOf behind root-branch anyOf omits example",
			params: fields(
				"type", "object",
				"oneOf", []any{
					fields(
						"required", []any{"opts"},
						"properties", fields("opts", fields(
							"type", "object",
							"anyOf", []any{
								fields("oneOf", []any{fields("required", []any{"x"}), fields("required", []any{"y"})}),
								fields("required", []any{"alt"}),
							},
						)),
					),
					fields("required", []any{"alt"}),
				},
			),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/oneOf/0/properties/opts/anyOf/0/oneOf/0/required",
			want:   []string{"oneOf constraint", `argument "opts"`, `send all of "x"`, `send all of "y"`},
			reject: []string{"Example:"},
		},
		{
			name: "deepest nested oneOf is holder",
			params: optsOneOfParams(nil,
				fields("oneOf", []any{
					fields("required", []any{"x"}), fields("required", []any{"y"}),
				}),
				fields("required", []any{"alt"})),
			args:   map[string]any{"opts": map[string]any{"z": 1}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/oneOf/0/required",
			want:   []string{`send all of "x"`, `send all of "y"`},
			reject: []string{`send all of "alt"`},
		},
		{
			name: "scalar oneOf branches explained",
			params: fields("type", "object", "properties", fields("opts", fields(
				"type", "string",
				"oneOf", []any{fields("const", "a"), fields("const", "b")},
			))),
			args:  map[string]any{"opts": "c"},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/const",
			want:  []string{"oneOf constraint", `must equal "a"`, `must equal "b"`},
		},
		{
			name: "nested leaf constraint named",
			params: optsOneOfParams(nil,
				fields("required", []any{"a"}, "properties", fields("a", fields("type", "integer"))),
				fields("required", []any{"b"})),
			args:   map[string]any{"opts": map[string]any{"a": "not-an-int"}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/type",
			want:   []string{`failing branch constraint is "type"`},
			reject: []string{"not the argument's own type or value"},
		},
		{
			name: "example omitted when root oneOf untraversed",
			params: fields("type", "object",
				"properties", fields("opts", fields("type", "object", "oneOf", []any{
					fields("required", []any{"x"}), fields("required", []any{"y"}),
				})),
				"oneOf", []any{
					fields("required", []any{"task"}), fields("required", []any{"alt"}),
				}),
			args:   map[string]any{"opts": map[string]any{"z": 1}, "task": "t"},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
		{
			name: "exclusive minimum example generated",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "number", "exclusiveMinimum", 0)))),
			args:  map[string]any{"opts": map[string]any{"n": 0}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/exclusiveMinimum",
			want:  []string{`Example: {"opts": {"n": 1}}`},
		},
		{
			name: "holder exclusive minimum example generated",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "number", "exclusiveMinimum", 0))),
				fields("required", []any{"n"})),
			args:  map[string]any{"opts": map[string]any{}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"n": 1}}`},
		},
		{
			name: "exclusive maximum example generated",
			params: optsOneOfParams(nil, fields("required", []any{"n"}, "properties", fields("n",
				fields("type", "number", "exclusiveMaximum", 0)))),
			args:  map[string]any{"opts": map[string]any{"n": 0}},
			field: "opts/n",
			loc:   "/properties/opts/oneOf/0/properties/n/exclusiveMaximum",
			want:  []string{`Example: {"opts": {"n": -1}}`},
		},
		{
			name: "holder exclusive maximum example generated",
			params: optsOneOfParams(
				fields("properties", fields("n", fields("type", "number", "exclusiveMaximum", 0))),
				fields("required", []any{"n"})),
			args:  map[string]any{"opts": map[string]any{}},
			field: "opts",
			loc:   "/properties/opts/oneOf/0/required",
			want:  []string{`Example: {"opts": {"n": -1}}`},
		},
		{
			name: "const on required property named",
			params: optsOneOfParams(nil,
				fields("required", []any{"a"}, "properties", fields("a", fields("const", 7))),
				fields("required", []any{"b"})),
			args:   map[string]any{"opts": map[string]any{"a": 1}},
			field:  "opts/a",
			loc:    "/properties/opts/oneOf/0/properties/a/const",
			want:   []string{`failing branch constraint is "const"`},
			reject: []string{"not the argument's own type or value"},
		},
		{
			name: "dynamicRef property omitted",
			params: fields("type", "object",
				"$defs", fields("intField", fields("$dynamicAnchor", "intField", "type", "integer")),
				"properties", fields("opts", fields("type", "object", "oneOf", []any{
					fields("required", []any{"n"}, "properties", fields("n",
						fields("$dynamicRef", "#intField"))),
				}))),
			args:   map[string]any{"opts": map[string]any{}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/required",
			reject: []string{"Example:"},
		},
	})
}
