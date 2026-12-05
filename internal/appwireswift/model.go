package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"primeradiant.com/evener/internal/appwiregen"
)

// rawMessageType and timeTimeType get mapping rules of their own instead of
// the generic named-type rules: json.RawMessage's bytes are already JSON, and
// time.Time is a struct whose fields are encoding/json internals that marshal
// as one RFC 3339 string.
var (
	rawMessageType = reflect.TypeFor[json.RawMessage]()
	timeTimeType   = reflect.TypeFor[time.Time]()
)

// goZeroTime is how encoding/json writes the zero time.Time. A Swift time
// field defaults to it, so a value built in Swift encodes exactly what Go
// writes for an unset time.
const goZeroTime = "0001-01-01T00:00:00Z"

type typeKind int

const (
	kindString typeKind = iota
	kindInt
	kindUInt
	kindDouble
	kindBool
	kindData
	kindJSON
	kindTime
	kindArray
	kindDict
	kindStruct
	kindEnum
)

// swiftType is a field's Swift type, Optional aside: optionality belongs to
// the field, because only a Go pointer (or a nullable or nil-only override)
// makes one.
type swiftType struct {
	kind typeKind
	// name is the Swift type name of a struct or enum.
	name string
	// elem is an array's or dictionary's element type.
	elem *swiftType
}

func (t swiftType) decl() string {
	switch t.kind {
	case kindString, kindTime:
		return "String"
	case kindInt:
		return "Int"
	case kindUInt:
		return "UInt"
	case kindDouble:
		return "Double"
	case kindBool:
		return "Bool"
	case kindData:
		return "Data"
	case kindJSON:
		return "JSONValue"
	case kindArray:
		return "[" + t.elem.decl() + "]"
	case kindDict:
		return "[String: " + t.elem.decl() + "]"
	case kindStruct, kindEnum:
		return t.name
	}
	panic(fmt.Sprintf("appwireswift: unknown type kind %d", t.kind))
}

// zero is the Swift expression for the Go zero value of t.
func (t swiftType) zero() string {
	switch t.kind {
	case kindString:
		return `""`
	case kindTime:
		return swiftStringLiteral(goZeroTime)
	case kindInt, kindUInt, kindDouble:
		return "0"
	case kindBool:
		return "false"
	case kindData:
		return "Data()"
	case kindJSON:
		return ".null"
	case kindArray:
		return "[]"
	case kindDict:
		return "[:]"
	case kindStruct:
		return t.name + "()"
	case kindEnum:
		return t.name + `(rawValue: "")`
	}
	panic(fmt.Sprintf("appwireswift: unknown type kind %d", t.kind))
}

// omitRule says when encoding leaves a field out, mirroring its Go tag.
type omitRule int

const (
	// omitNever writes the field every time.
	omitNever omitRule = iota
	// omitEmpty is Go's omitempty: false, 0, "", and empty collections are
	// left out. A struct value is never empty to encoding/json.
	omitEmpty
	// omitZero is Go's omitzero: the type's zero value is left out. A
	// collection under omitzero is an Optional instead, because Go writes
	// its empty value and leaves out only nil.
	omitZero
)

type fieldModel struct {
	jsonName string
	// property is the Swift property name, unescaped.
	property string
	typ      swiftType
	// optional fields are Swift Optionals: Go pointers, and slices whose nil
	// and empty values mean different things on the wire.
	optional bool
	omit     omitRule
	// boxed fields close a cycle of value types and are stored in a WireBox.
	boxed bool
	doc   string
	// zeroOverride replaces typ.zero() when a custom Go marshaler writes
	// something other than the plain zero for this field.
	zeroOverride string
	// target is the Go struct type this field holds inline, for cycle
	// detection; nil for every other field.
	target reflect.Type
}

func (f fieldModel) zero() string {
	if f.optional {
		return "nil"
	}
	if f.zeroOverride != "" {
		return f.zeroOverride
	}
	return f.typ.zero()
}

type structModel struct {
	name   string
	goType reflect.Type
	fields []fieldModel
}

type enumValue struct {
	member string
	value  string
	doc    string
}

type enumModel struct {
	name   string
	goType reflect.Type
	values []enumValue
}

// registry accumulates the Swift types reachable from the catalog, keyed by
// Swift name. Two Go types in different packages can share a name; when they
// would generate the same Swift the dedup is invisible and safe, and when they
// differ there is no single correct Swift type to emit, so the generator
// panics.
type registry struct {
	structs map[string]*structModel
	enums   map[string]*enumModel
	// byType maps every registered Go struct to its Swift name. A type is
	// recorded before its fields are walked, so a type that reaches itself
	// is registered once.
	byType map[reflect.Type]string
	// seen is every Go type the catalog reaches, for checkCustomJSON.
	seen map[reflect.Type]bool
}

func newRegistry() *registry {
	return &registry{
		structs: map[string]*structModel{},
		enums:   map[string]*enumModel{},
		byType:  map[reflect.Type]string{},
		seen:    map[reflect.Type]bool{},
	}
}

// shadowingNames are type and macro names that the Swift standard library,
// Swift concurrency, Foundation, Observation, or SwiftUI already declare. A
// generated type of the same name would shadow the system one in every file
// that imports AppWireTypes (Task) or make it ambiguous (Thread), so it is
// renamed by swiftTypeName.
var shadowingNames = map[string]bool{
	// Standard library and concurrency.
	"Any": true, "AnyObject": true, "Array": true, "Bool": true, "Character": true,
	"Clock": true, "Codable": true, "Collection": true, "Decodable": true, "Dictionary": true,
	"Double": true, "Duration": true, "Encodable": true, "Equatable": true, "Error": true,
	"Executor": true, "Float": true, "Hashable": true, "Hasher": true, "Identifiable": true,
	"Int": true, "Job": true, "Mirror": true, "Never": true, "Optional": true,
	"Range": true, "Result": true, "Sendable": true, "Sequence": true, "Set": true,
	"String": true, "Substring": true, "Task": true, "TaskGroup": true, "TaskPriority": true,
	"UInt": true, "Unicode": true, "Void": true,
	// Foundation.
	"AttributedString": true, "Bundle": true, "Calendar": true, "CharacterSet": true, "Data": true,
	"Date": true, "DateComponents": true, "DateInterval": true, "Decimal": true, "Expression": true,
	"FileManager": true, "Formatter": true, "Host": true, "IndexPath": true, "IndexSet": true,
	"Locale": true, "Measurement": true, "Notification": true, "NotificationCenter": true, "Operation": true,
	"OperationQueue": true, "Port": true, "Predicate": true, "Process": true, "ProcessInfo": true,
	"Progress": true, "RunLoop": true, "Scanner": true, "Stream": true, "Thread": true,
	"TimeZone": true, "Timer": true, "Unit": true, "URL": true, "URLRequest": true,
	"URLSession": true, "UserDefaults": true, "UUID": true,
	// Observation and SwiftUI.
	"Alignment": true, "Animation": true, "Angle": true, "App": true, "Axis": true,
	"Binding": true, "Button": true, "Canvas": true, "Color": true, "Divider": true,
	"Edge": true, "Entry": true, "Environment": true, "Font": true, "Form": true,
	"Gradient": true, "Grid": true, "Group": true, "Image": true, "Label": true,
	"Layout": true, "Link": true, "List": true, "Material": true, "Menu": true,
	"Namespace": true, "Observable": true, "Path": true, "Picker": true, "Scene": true,
	"Section": true, "Shape": true, "Spacer": true, "State": true, "Tab": true,
	"Table": true, "Text": true, "Toggle": true, "Transaction": true, "View": true,
	"Visibility": true, "Window": true,
}

// handwrittenSwiftNames are the types AppWireTypes declares by hand beside
// the generated ones.
var handwrittenSwiftNames = map[string]bool{
	"JSONValue": true, "NoParams": true, "WireMethod": true, "WireNotification": true,
	"WireCodingKey": true, "WireBox": true, "WireProtocol": true,
}

// swiftTypeName is the Swift name for a Go type name: the same name, unless a
// system framework already uses it. Then it gains the prefix Wire, or AppWire
// when Wire plus the name is one of this module's own hand-written types.
func swiftTypeName(goName string) string {
	if !shadowingNames[goName] {
		return goName
	}
	if handwrittenSwiftNames["Wire"+goName] {
		return "AppWire" + goName
	}
	return "Wire" + goName
}

// addStruct registers t and every type its fields reach, and returns t's
// Swift name.
func (r *registry) addStruct(t reflect.Type) string {
	if name, ok := r.byType[t]; ok {
		return name
	}
	r.seen[t] = true
	if t.Name() == "" {
		panic("appwireswift: anonymous struct type has no name to register: " + t.String())
	}
	name := swiftTypeName(t.Name())
	if handwrittenSwiftNames[name] {
		panic(fmt.Sprintf("appwireswift: %s would generate %s, which AppWireTypes declares by hand", typeIdentity(t), name))
	}
	if handwrittenTypes[t] {
		// The Swift type is written by hand, but the types its fields use
		// are still generated.
		r.byType[t] = name
		r.fieldsOf(t)
		return name
	}
	if _, isEnum := r.enums[name]; isEnum {
		panic(fmt.Sprintf("appwireswift: type name %q is both a struct (%s) and a string enum", name, typeIdentity(t)))
	}
	r.byType[t] = name
	model := &structModel{name: name, goType: t, fields: r.fieldsOf(t)}
	if prev, ok := r.structs[name]; ok {
		if emitStruct(prev) != emitStruct(model) {
			panic(fmt.Sprintf(
				"appwireswift: type name %q collides between %s and %s; give one a distinct Go type name so the generated Swift has a single, correct type",
				name, typeIdentity(prev.goType), typeIdentity(t)))
		}
		return name
	}
	r.structs[name] = model
	return name
}

func typeIdentity(t reflect.Type) string {
	if t == nil {
		return "<nil>"
	}
	if pkg := t.PkgPath(); pkg != "" {
		return pkg + "." + t.Name()
	}
	return t.String()
}

// addEnum registers a named Go string type as an open Swift enum when the
// clients' shared enum table lists it or its package declares typed
// constants for it, and reports whether it did. The table's value list is
// authoritative where it exists, because some of its values come from Go
// state machines rather than constants.
func (r *registry) addEnum(t reflect.Type) (string, bool) {
	if t.Kind() != reflect.String || t.Name() == "" || t.PkgPath() == "" {
		return "", false
	}
	name := swiftTypeName(t.Name())
	if prev, ok := r.enums[name]; ok {
		if prev.goType != t {
			panic(fmt.Sprintf("appwireswift: string enum name %q collides between %s and %s", name, typeIdentity(prev.goType), typeIdentity(t)))
		}
		return name, true
	}
	constants := appwiregen.StringConstants(t.PkgPath(), t.Name())
	values := make([]string, 0, len(constants))
	for _, constant := range constants {
		values = append(values, constant.Value)
	}
	for _, listed := range appwiregen.StringEnums {
		if listed.GoType == t {
			name, values = swiftTypeName(listed.TypeName), listed.Values
		}
	}
	if len(values) == 0 {
		return "", false
	}
	r.addListedEnum(name, t, values)
	return name, true
}

// addListedEnum registers an open Swift enum with exactly values, in order.
// goType may be nil for a value list with no Go type of its own.
func (r *registry) addListedEnum(name string, goType reflect.Type, values []string) {
	if handwrittenSwiftNames[name] {
		panic(fmt.Sprintf("appwireswift: string enum %s would generate %s, which AppWireTypes declares by hand", typeIdentity(goType), name))
	}
	if _, isStruct := r.structs[name]; isStruct {
		panic(fmt.Sprintf("appwireswift: type name %q is both a string enum (%s) and a struct", name, typeIdentity(goType)))
	}
	if prev, ok := r.enums[name]; ok && prev.goType != goType {
		panic(fmt.Sprintf("appwireswift: string enum name %q collides between %s and %s", name, typeIdentity(prev.goType), typeIdentity(goType)))
	}
	docs := map[string]string{}
	if goType != nil {
		for _, constant := range appwiregen.StringConstants(goType.PkgPath(), goType.Name()) {
			if _, seen := docs[constant.Value]; !seen {
				docs[constant.Value] = constant.Doc
			}
		}
	}
	r.enums[name] = &enumModel{name: name, goType: goType, values: enumValues(values, docs)}
}

// enumValues names each known value after the value itself, so the Swift
// member reads like the wire, except that a value whose member would be none
// is named noneValue. A repeated value collapses into one member.
func enumValues(values []string, docs map[string]string) []enumValue {
	var out []enumValue
	seen := map[string]bool{}
	used := map[string]bool{}
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		member := identifierFromWire(value, "empty")
		if member == "none" {
			// Optional's own .none would win wherever the enum is held in an
			// Optional, so `x == .none` would silently compare against nil.
			member = "noneValue"
		}
		member = uniqueName(member, used, reservedEnumMembers)
		out = append(out, enumValue{member: member, value: value, doc: docs[value]})
	}
	return out
}

// reservedEnumMembers are names an open enum already declares.
var reservedEnumMembers = map[string]bool{"rawValue": true, "allKnown": true, "init": true, "hashValue": true}

// reservedProperties are names a generated struct already declares.
var reservedProperties = map[string]bool{"hashValue": true}

// uniqueName returns name, or name followed by the smallest integer from 2
// that is not yet used, and marks the result used. Collisions resolve in
// declaration order, so the first claimant keeps the plain name.
func uniqueName(name string, used, reserved map[string]bool) string {
	candidate := name
	for n := 2; used[candidate] || reserved[candidate]; n++ {
		candidate = fmt.Sprintf("%s%d", name, n)
	}
	used[candidate] = true
	return candidate
}

// typeOf maps a field's Go type, pointer already stripped, to Swift.
func (r *registry) typeOf(t reflect.Type) swiftType {
	r.seen[t] = true
	switch {
	case t == rawMessageType:
		return swiftType{kind: kindJSON}
	case t == timeTimeType:
		return swiftType{kind: kindTime}
	case t.Kind() == reflect.Interface:
		return swiftType{kind: kindJSON}
	case t.Kind() == reflect.Pointer:
		// A pointer inside a slice or map: encoding/json writes nil as null,
		// which every generated struct decodes as its zero value.
		return r.typeOf(t.Elem())
	case t.Kind() == reflect.String:
		if name, ok := r.addEnum(t); ok {
			return swiftType{kind: kindEnum, name: name}
		}
		return swiftType{kind: kindString}
	case t.Kind() == reflect.Bool:
		return swiftType{kind: kindBool}
	case isSignedKind(t.Kind()):
		return swiftType{kind: kindInt}
	case isUnsignedKind(t.Kind()):
		return swiftType{kind: kindUInt}
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		return swiftType{kind: kindDouble}
	case t.Kind() == reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return swiftType{kind: kindData}
		}
		elem := r.typeOf(t.Elem())
		return swiftType{kind: kindArray, elem: &elem}
	case t.Kind() == reflect.Map:
		if t.Key().Kind() != reflect.String {
			panic(fmt.Sprintf("appwireswift: map key %s is not a string; no Swift mapping rule", t.Key()))
		}
		elem := r.typeOf(t.Elem())
		return swiftType{kind: kindDict, elem: &elem}
	case t.Kind() == reflect.Struct:
		return swiftType{kind: kindStruct, name: r.addStruct(t)}
	}
	panic(fmt.Sprintf("appwireswift: unsupported field kind %s (%s) has no Swift mapping rule", t.Kind(), t))
}

func isSignedKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return true
	}
	return false
}

func isUnsignedKind(k reflect.Kind) bool {
	switch k {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	}
	return false
}

// fieldsOf builds t's Swift fields from its JSON-visible Go fields.
func (r *registry) fieldsOf(t reflect.Type) []fieldModel {
	used := map[string]bool{}
	var out []fieldModel
	jsonFields := wireFields(t)
	overrides := fieldOverrides[t]
	for _, jf := range jsonFields {
		if jf.viaPointer {
			panic(fmt.Sprintf("appwireswift: %s reaches field %q through an embedded pointer; encoding/json drops every such field while the pointer is nil, which no Swift rule here models", typeIdentity(t), jf.name))
		}
		if hasTagOption(jf.opts, "string") {
			panic(fmt.Sprintf("appwireswift: %s.%s uses the ,string tag option, which no Swift rule here models", typeIdentity(t), jf.field.Name))
		}
		ft := jf.field.Type
		optional := false
		for ft.Kind() == reflect.Pointer {
			optional = true
			ft = ft.Elem()
		}
		if jf.field.Tag.Get("appwire") == "nullable" {
			optional = true
		}
		omitempty := hasTagOption(jf.opts, "omitempty")
		omitzero := hasTagOption(jf.opts, "omitzero")
		if omitzero && (ft.Kind() == reflect.Slice || ft.Kind() == reflect.Map) {
			// omitzero leaves out only a nil collection and writes an empty
			// one, and the hub gives the two different meanings (an absent
			// outputImages list says nothing; an empty one says the images are
			// gone), so the Swift field is an Optional omitted when nil.
			optional = true
		}
		field := fieldModel{
			jsonName: jf.name,
			property: uniqueName(identifierFromWire(jf.name, "field"), used, reservedProperties),
			typ:      r.typeOf(ft),
			optional: optional,
			doc:      appwiregen.FieldDoc(jf.owner.PkgPath(), jf.owner.Name(), jf.field.Name),
		}
		if ft.Kind() == reflect.Struct && ft != timeTimeType {
			field.target = ft
		}
		switch {
		case optional && (omitempty || omitzero):
			field.omit = omitEmpty
		case optional:
			field.omit = omitNever
		case omitzero:
			field.omit = omitZero
		case omitempty && field.typ.kind != kindStruct && field.typ.kind != kindTime:
			field.omit = omitEmpty
		}
		if override, ok := overrides[jf.name]; ok {
			override(&field)
		}
		out = append(out, field)
	}
	return out
}

// wireField is one field encoding/json reads and writes for a struct, after
// embedded structs are flattened and name conflicts resolved.
type wireField struct {
	name string
	// opts is the tag's comma-separated options after the name.
	opts   string
	tagged bool
	index  []int
	field  reflect.StructField
	// owner is the struct that declares the field, where its doc comment is.
	owner reflect.Type
	// viaPointer is set when an embedded pointer struct lies on the way to the
	// field.
	viaPointer bool
}

// wireFields returns t's JSON-visible fields in encoding/json's order, applying
// its rules exactly: anonymous untagged struct fields are flattened breadth
// first (exported fields of an unexported embedded struct included), a name
// declared at a shallower depth hides deeper ones, and at equal depth a tagged
// field beats untagged ones while two equally ranked fields cancel each other
// out. Fields a custom marshaler adds (wireExtraFields) follow.
func wireFields(t reflect.Type) []wireField {
	type level struct {
		typ        reflect.Type
		index      []int
		viaPointer bool
	}
	var fields []wireField
	next := []level{{typ: t}}
	visited := map[reflect.Type]bool{}
	for len(next) > 0 {
		current := next
		next = nil
		queued := map[reflect.Type]bool{}
		for _, l := range current {
			if visited[l.typ] {
				continue
			}
			visited[l.typ] = true
			for i := range l.typ.NumField() {
				sf := l.typ.Field(i)
				if sf.Anonymous {
					ft := sf.Type
					if ft.Kind() == reflect.Pointer {
						ft = ft.Elem()
					}
					if !sf.IsExported() && ft.Kind() != reflect.Struct {
						continue
					}
				} else if !sf.IsExported() {
					continue
				}
				tag := sf.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, opts, _ := strings.Cut(tag, ",")
				if !isValidTag(name) {
					name = ""
				}
				index := append(slices.Clone(l.index), i)
				ft := sf.Type
				if ft.Name() == "" && ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if name != "" || !sf.Anonymous || ft.Kind() != reflect.Struct {
					tagged := name != ""
					if name == "" {
						name = sf.Name
					}
					fields = append(fields, wireField{name: name, opts: opts, tagged: tagged, index: index, field: sf, owner: l.typ, viaPointer: l.viaPointer})
					continue
				}
				if queued[ft] {
					panic(fmt.Sprintf("appwireswift: %s embeds %s twice at one depth; encoding/json's annihilation rule for that is not modeled", typeIdentity(t), ft))
				}
				queued[ft] = true
				next = append(next, level{typ: ft, index: index, viaPointer: l.viaPointer || sf.Type.Kind() == reflect.Pointer})
			}
		}
	}

	sort.SliceStable(fields, func(i, j int) bool {
		a, b := fields[i], fields[j]
		if a.name != b.name {
			return a.name < b.name
		}
		if len(a.index) != len(b.index) {
			return len(a.index) < len(b.index)
		}
		if a.tagged != b.tagged {
			return a.tagged
		}
		return slices.Compare(a.index, b.index) < 0
	})
	var dominant []wireField
	for i := 0; i < len(fields); {
		j := i + 1
		for j < len(fields) && fields[j].name == fields[i].name {
			j++
		}
		group := fields[i:j]
		if len(group) == 1 || len(group[0].index) != len(group[1].index) || group[0].tagged != group[1].tagged {
			dominant = append(dominant, group[0])
		}
		i = j
	}
	sort.Slice(dominant, func(i, j int) bool { return slices.Compare(dominant[i].index, dominant[j].index) < 0 })

	if extra, ok := wireExtraFields[t]; ok {
		for _, ef := range wireFields(extra) {
			// The json:"-" field this stands in for documents itself as
			// absent from the client schema, which is no longer true here, so
			// the extra field carries no doc comment.
			ef.index = append([]int{t.NumField()}, ef.index...)
			dominant = append(dominant, ef)
		}
	}
	return dominant
}

func hasTagOption(opts, option string) bool {
	return slices.Contains(strings.Split(opts, ","), option)
}

// isValidTag is encoding/json's rule for a usable tag name.
func isValidTag(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

// identifierFromWire turns a wire string (a JSON key, an enum value) into a
// lowerCamelCase Swift identifier: every character that cannot appear in an
// identifier is a word boundary, the first word starts lowercase (a leading
// run of capitals, as in "URLPath", lowercases as one word), and later words
// start uppercase. An identifier that would start with a digit gains a
// leading underscore. empty names the identifier for a value with no letters
// or digits at all.
func identifierFromWire(wire, empty string) string {
	words := strings.FieldsFunc(wire, func(r rune) bool {
		return r >= unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(words) == 0 {
		return empty
	}
	var b strings.Builder
	b.WriteString(lowerLeadingCapitals(words[0]))
	for _, word := range words[1:] {
		b.WriteString(strings.ToUpper(word[:1]))
		b.WriteString(word[1:])
	}
	out := b.String()
	if out[0] >= '0' && out[0] <= '9' {
		out = "_" + out
	}
	return out
}

// lowerLeadingCapitals lowercases a word's leading capitals: "Name" becomes
// "name", "URL" becomes "url", and "URLPath" becomes "urlPath".
func lowerLeadingCapitals(word string) string {
	runes := []rune(word)
	n := 0
	for n < len(runes) && unicode.IsUpper(runes[n]) {
		n++
	}
	if n > 1 && n < len(runes) && unicode.IsLower(runes[n]) {
		n--
	}
	for i := range n {
		runes[i] = unicode.ToLower(runes[i])
	}
	return string(runes)
}

// swiftKeywords are the words a Swift declaration or member reference must
// escape with backticks.
var swiftKeywords = map[string]bool{
	"associatedtype": true, "class": true, "deinit": true, "enum": true, "extension": true,
	"fileprivate": true, "func": true, "import": true, "init": true, "inout": true,
	"internal": true, "let": true, "open": true, "operator": true, "private": true,
	"precedencegroup": true, "protocol": true, "public": true, "rethrows": true, "static": true,
	"struct": true, "subscript": true, "typealias": true, "var": true, "break": true,
	"case": true, "catch": true, "continue": true, "default": true, "defer": true,
	"do": true, "else": true, "fallthrough": true, "for": true, "guard": true,
	"if": true, "in": true, "repeat": true, "return": true, "throw": true,
	"switch": true, "where": true, "while": true, "Any": true, "as": true,
	"await": true, "false": true, "is": true, "nil": true, "self": true,
	"Self": true, "super": true, "throws": true, "true": true, "try": true,
	"Type": true, "Protocol": true, "some": true, "any": true,
}

// escaped returns a Swift identifier, backticked when it is a keyword.
func escaped(identifier string) string {
	if swiftKeywords[identifier] {
		return "`" + identifier + "`"
	}
	return identifier
}

// swiftStringLiteral renders s as a Swift string literal.
func swiftStringLiteral(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u{%x}`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// boxCycles marks every optional field whose struct type lies in the same
// strongly connected component of the inline-containment graph as the struct
// holding it. Swift stores an Optional struct inline, so such a field would
// make the type infinitely large; Go only allows the cycle through a pointer,
// so boxing the optional edges breaks every cycle, and nothing else is boxed.
func (r *registry) boxCycles() {
	component := r.components()
	for _, model := range r.structs {
		for i := range model.fields {
			f := &model.fields[i]
			if f.target == nil || !f.optional {
				continue
			}
			targetName, ok := r.byType[f.target]
			if !ok {
				continue
			}
			if component[targetName] == component[model.name] {
				f.boxed = true
			}
		}
	}
}

// components returns each struct's strongly connected component in the graph
// whose edges are fields holding another struct inline (not through an array
// or dictionary). Tarjan's algorithm, over names visited in sorted order so the
// result is deterministic.
func (r *registry) components() map[string]int {
	names := make([]string, 0, len(r.structs))
	for name := range r.structs {
		names = append(names, name)
	}
	sort.Strings(names)
	edges := map[string][]string{}
	for _, name := range names {
		for _, f := range r.structs[name].fields {
			if f.target == nil {
				continue
			}
			if target, ok := r.byType[f.target]; ok && r.structs[target] != nil {
				edges[name] = append(edges[name], target)
			}
		}
	}
	index := map[string]int{}
	low := map[string]int{}
	onStack := map[string]bool{}
	var stack []string
	component := map[string]int{}
	next, nextComponent := 0, 0
	var connect func(string)
	connect = func(v string) {
		index[v], low[v] = next, next
		next++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range edges[v] {
			if _, seen := index[w]; !seen {
				connect(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] == index[v] {
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				component[w] = nextComponent
				if w == v {
					break
				}
			}
			nextComponent++
		}
	}
	for _, name := range names {
		if _, seen := index[name]; !seen {
			connect(name)
		}
	}
	return component
}
