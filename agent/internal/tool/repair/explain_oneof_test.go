package repair

import (
	"testing"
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
		"/not":                          "not", // root-level not
		"not":                           "not",
		"/properties/x/not":             "", // nested/leaf keep their leaf keyword
		"/properties/opts/oneOf/0/type": "",
		"/anyOf/0/type":                 "",
		"/allOf/1/enum":                 "",
		"/properties/x/maxLength":       "",
		"/required":                     "",
		"":                              "",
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
