package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appwiregen"
)

// schemaVersion numbers the layout of the description itself. It changes when
// a reader of the previous layout would misread the new one.
const schemaVersion = 1

// Schema is the whole description.
type Schema struct {
	SchemaVersion   int    `json:"schemaVersion"`   //nolint:tagliatelle // camelCase, like the wire names it describes
	ProtocolVersion string `json:"protocolVersion"` //nolint:tagliatelle // camelCase, like the wire names it describes
	// Methods and Notifications are in catalog order.
	Methods       []Method       `json:"methods"`
	Notifications []Notification `json:"notifications"`
	// ErrorData names, sorted, the types a failed call's WireError.data can
	// hold.
	ErrorData []string `json:"errorData"` //nolint:tagliatelle // camelCase, like the wire names it describes
	// Types holds every named type the entries above reach, and the types a
	// client needs that no entry names (appwiregen.UncataloguedRoots).
	Types map[string]Type `json:"types"`
}

// Method is one request. Params and Result are type expressions (see Field).
type Method struct {
	Name    string `json:"name"`
	Scope   string `json:"scope"`
	Summary string `json:"summary"`
	Params  string `json:"params"`
	Result  string `json:"result,omitempty"`
	// ResultArms replaces Result when the result is one of several types,
	// told apart by each arm's Constants.
	ResultArms []string `json:"resultArms,omitempty"` //nolint:tagliatelle // camelCase, like the wire names it describes
}

// Notification is one message the server sends unasked.
type Notification struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Payload string `json:"payload"`
}

// Type is a named struct or string type.
type Type struct {
	// Kind is "struct" or "string".
	Kind string `json:"kind"`
	// CustomEncoding marks a struct whose encoding has rules beyond its
	// fields' own.
	CustomEncoding bool `json:"customEncoding,omitempty"` //nolint:tagliatelle // camelCase, like the wire names it describes
	// ExtraKeys marks a struct whose encoding adds keys its fields do not
	// name.
	ExtraKeys bool `json:"extraKeys,omitempty"` //nolint:tagliatelle // camelCase, like the wire names it describes
	// Constants are a struct's fields that always hold one value, by name.
	Constants map[string]string `json:"constants,omitempty"`
	// Fields are a struct's, in wire order.
	Fields []Field `json:"fields,omitzero"`
	// Values are a string type's known values. The set is open: a client must
	// accept others.
	Values []string `json:"values,omitempty"`
}

// Field is one member of a struct.
type Field struct {
	Name string `json:"name"`
	// Type is "string", "bool", a Go numeric kind, "bytes" (base64), "time"
	// (RFC 3339), "json" (any JSON), "*T", "[]T", "map[string]T", or a name
	// in Schema.Types.
	Type string `json:"type"`
	// Omit is when the field is left off the wire: "" never, "empty" as Go's
	// omitempty, "zero" as Go's omitzero.
	Omit string `json:"omit,omitempty"`
	// Nullable marks a field whose null means something other than empty.
	Nullable bool   `json:"nullable,omitempty"`
	Doc      string `json:"doc,omitempty"`
}

const (
	omitEmpty = "empty"
	omitZero  = "zero"
)

// builder collects the named types reached so far.
type builder struct {
	types map[string]Type
	// goTypes is the Go type behind each name in types, recorded before the
	// type is walked so that a type reaching itself is walked once.
	goTypes map[string]reflect.Type
}

// build describes the catalog, plus the types reachable from roots, which are
// values of struct types.
func build(roots ...any) (Schema, error) {
	b := &builder{types: map[string]Type{}, goTypes: map[string]reflect.Type{}}
	schema := Schema{SchemaVersion: schemaVersion, ProtocolVersion: appwire.ProtocolVersion, Types: b.types}
	// SteeringKind has no Go type, so its name is held by none.
	b.goTypes["SteeringKind"] = nil
	b.types["SteeringKind"] = Type{Kind: "string", Values: events.AllSteeringKinds}
	// Clients share these whether or not a wire field has the type.
	for _, enum := range appwiregen.StringEnums {
		if _, err := b.stringType(enum.GoType); err != nil {
			return Schema{}, err
		}
	}
	for _, root := range appwiregen.ErrorDataRoots {
		name, err := b.valueType(root)
		if err != nil {
			return Schema{}, err
		}
		schema.ErrorData = append(schema.ErrorData, name)
	}
	slices.Sort(schema.ErrorData)
	for _, m := range appwire.Methods {
		method := Method{Name: m.Name, Scope: string(m.Scope), Summary: m.Summary}
		var err error
		if method.Params, err = b.valueType(m.Params); err != nil {
			return Schema{}, fmt.Errorf("%s params: %w", m.Name, err)
		}
		if arms, union := appwire.MethodResultArms[m.Name]; union {
			for _, arm := range arms {
				name, err := b.valueType(arm)
				if err != nil {
					return Schema{}, fmt.Errorf("%s result arm: %w", m.Name, err)
				}
				method.ResultArms = append(method.ResultArms, name)
			}
		} else if method.Result, err = b.valueType(m.Result); err != nil {
			return Schema{}, fmt.Errorf("%s result: %w", m.Name, err)
		}
		schema.Methods = append(schema.Methods, method)
	}
	for _, n := range appwire.Notifications {
		payload, err := b.valueType(n.Payload)
		if err != nil {
			return Schema{}, fmt.Errorf("%s payload: %w", n.Name, err)
		}
		schema.Notifications = append(schema.Notifications, Notification{Name: n.Name, Summary: n.Summary, Payload: payload})
	}
	for _, root := range roots {
		if _, err := b.valueType(root); err != nil {
			return Schema{}, err
		}
	}
	return schema, nil
}

// valueType returns the type expression for a catalog or root value, which is
// a struct (or a pointer to one) unless it is an opaque result.
func (b *builder) valueType(v any) (string, error) {
	t := reflect.TypeOf(v)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == nil:
		return "", errors.New("no Go type declared")
	case appwiregen.OpaqueResults[t]:
		return "json", nil
	case t.Kind() != reflect.Struct:
		return "", fmt.Errorf("%s is not a struct", t)
	}
	return b.typeExpr(t)
}

// typeExpr returns the type expression for t, adding the named types it
// reaches.
func (b *builder) typeExpr(t reflect.Type) (string, error) {
	if t.Kind() == reflect.Pointer {
		elem, err := b.typeExpr(t.Elem())
		return "*" + elem, err
	}
	if method := appwiregen.CustomJSONMethod(t); method != "" && !appwiregen.AccountedCustomJSON(t) {
		return "", fmt.Errorf("%s declares %s; say in appwiregen/customjson.go how it shapes the wire", appwiregen.TypeIdentity(t), method)
	}
	switch {
	case t == reflect.TypeFor[json.RawMessage](), t.Kind() == reflect.Interface:
		return "json", nil
	case t == reflect.TypeFor[time.Time]():
		return "time", nil
	}
	switch t.Kind() {
	case reflect.String:
		return b.stringType(t)
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return t.Kind().String(), nil
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return "bytes", nil
		}
		elem, err := b.typeExpr(t.Elem())
		return "[]" + elem, err
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return "", fmt.Errorf("map key %s is not a string", t.Key())
		}
		elem, err := b.typeExpr(t.Elem())
		return "map[string]" + elem, err
	case reflect.Struct:
		return b.structType(t)
	}
	return "", fmt.Errorf("unsupported kind %s (%s)", t.Kind(), t)
}

// claim reserves name in types for t. It reports false when t already holds it,
// and fails when another type does.
func (b *builder) claim(name string, t reflect.Type) (bool, error) {
	if name == "" {
		return false, fmt.Errorf("anonymous type %s has no name to describe it by", t)
	}
	if prev, ok := b.goTypes[name]; ok {
		if prev != t {
			return false, fmt.Errorf("%s and %s share the name %s", appwiregen.TypeIdentity(prev), appwiregen.TypeIdentity(t), name)
		}
		return false, nil
	}
	b.goTypes[name] = t
	return true, nil
}

// stringType describes a string type by name when it is a shared enum or
// declares constants, and any other as a plain string.
func (b *builder) stringType(t reflect.Type) (string, error) {
	name := t.Name()
	var values []string
	for _, constant := range appwiregen.StringConstants(t.PkgPath(), name) {
		if !slices.Contains(values, constant.Value) {
			values = append(values, constant.Value)
		}
	}
	// The shared table is authoritative where it lists t: some of its values
	// come from state machines rather than constants.
	for _, enum := range appwiregen.StringEnums {
		if enum.GoType == t {
			name, values = enum.TypeName, enum.Values
		}
	}
	if len(values) == 0 {
		return "string", nil
	}
	fresh, err := b.claim(name, t)
	if fresh {
		b.types[name] = Type{Kind: "string", Values: values}
	}
	return name, err
}

func (b *builder) structType(t reflect.Type) (string, error) {
	fresh, err := b.claim(t.Name(), t)
	if !fresh {
		return t.Name(), err
	}
	described := Type{
		Kind:           "struct",
		CustomEncoding: appwiregen.ValueDependentJSON[t],
		ExtraKeys:      appwiregen.ExtraKeysJSON[t] != "",
		Constants:      appwire.StringDiscriminators[t],
		Fields:         []Field{},
	}
	for _, jf := range appwiregen.JSONFieldsWithExtras(t) {
		if appwiregen.HasTagOption(jf.Opts, "string") {
			return "", fmt.Errorf("%s.%s uses the ,string tag option, which the description cannot say", appwiregen.TypeIdentity(t), jf.Field.Name)
		}
		expr, err := b.typeExpr(jf.Field.Type)
		if err != nil {
			return "", fmt.Errorf("%s.%s: %w", t.Name(), jf.Field.Name, err)
		}
		field := Field{Name: jf.Name, Type: expr, Doc: appwiregen.FieldDoc(jf.Owner.PkgPath(), jf.Owner.Name(), jf.Field.Name)}
		switch {
		case appwiregen.HasTagOption(jf.Opts, "omitzero"):
			field.Omit = omitZero
		case appwiregen.HasTagOption(jf.Opts, "omitempty"):
			field.Omit = omitEmpty
		}
		// Omitted only when nil is what omitzero means.
		if appwiregen.OmittedOnlyWhenNil[t][jf.Name] {
			field.Omit = omitZero
		}
		field.Nullable = jf.Field.Tag.Get("appwire") == "nullable"
		described.Fields = append(described.Fields, field)
	}
	b.types[t.Name()] = described
	return t.Name(), nil
}

// encode renders the description as the committed file holds it.
func encode(schema Schema) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(schema); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
