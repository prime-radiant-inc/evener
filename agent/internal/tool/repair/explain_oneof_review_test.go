package repair

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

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
			want:   []string{"oneOf constraint", `send all of "a"`},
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
			args:   map[string]any{"opts": map[string]any{"a": 1}},
			field:  "opts",
			loc:    "/properties/opts/oneOf/0/allOf/0/required",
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
			want:   []string{"oneOf constraint", `send all of "a"`, `do not send "z"`},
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
