package main

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appwiregen"
)

// testFiles renders the Swift the conformance and recorded-frame tests
// dispatch through: from a corpus type name, a method name or a notification
// name to the generated type that decodes it. The switches are generated so
// no test names a wire type by hand, and every catalog entry is reachable.
func testFiles(model *catalogModel) map[string]string {
	var b strings.Builder
	b.WriteString(generatedHeader)
	b.WriteString("\nimport AppWireTypes\nimport Foundation\n\n")

	b.WriteString("/// Decodes Go's JSON for the named corpus type into its Swift type and\n")
	b.WriteString("/// re-encodes it, or returns nil for a name this catalog does not generate.\n")
	b.WriteString("func conformanceRoundTrip(typeName: String, json: Data) throws -> ConformanceResult? {\n")
	b.WriteString("    switch typeName {\n")
	names := slices.Collect(maps.Keys(model.reg.structs))
	names = slices.AppendSeq(names, maps.Keys(model.reg.enums))
	for t := range appwiregen.ValueDependentJSON {
		names = append(names, model.reg.byType[t])
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(&b, "    case %s:\n        return try reencode(%s.self, from: json)\n", swiftStringLiteral(name), name)
	}
	for _, union := range model.unions {
		fmt.Fprintf(&b, "    case %s:\n", swiftStringLiteral(union.name))
		fmt.Fprintf(&b, "        let value: %s = try decodeWire(%s.self, from: json)\n", union.name, union.name)
		b.WriteString("        let arm: String\n")
		b.WriteString("        switch value {\n")
		for _, arm := range union.arms {
			fmt.Fprintf(&b, "        case .%s: arm = %s\n", escaped(arm.caseName), swiftStringLiteral(arm.typeName))
		}
		b.WriteString("        case .unknown: arm = \"unknown\"\n")
		b.WriteString("        }\n")
		b.WriteString("        return ConformanceResult(json: try encodeWire(value), arm: arm)\n")
	}
	b.WriteString("    default:\n        return nil\n    }\n}\n\n")

	b.WriteString("/// Decodes a request's params with the catalog handle for its method and\n")
	b.WriteString("/// returns them re-encoded, or nil for a method the catalog does not declare.\n")
	b.WriteString("func decodeRequestParams(method: String, json: Data) throws -> JSONValue? {\n")
	b.WriteString("    switch method {\n")
	for _, m := range model.methods {
		fmt.Fprintf(&b, "    case %s:\n        return try decodeParams(WireMethod<%s, %s>.%s, named: method, from: json)\n", swiftStringLiteral(m.wire), m.params, m.result, escaped(m.member))
	}
	b.WriteString("    default:\n        return nil\n    }\n}\n\n")

	b.WriteString("/// Decodes a response's result with the catalog handle for its method and\n")
	b.WriteString("/// returns it re-encoded, or nil for a method the catalog does not declare.\n")
	b.WriteString("func decodeResponseResult(method: String, json: Data) throws -> JSONValue? {\n")
	b.WriteString("    switch method {\n")
	for _, m := range model.methods {
		fmt.Fprintf(&b, "    case %s:\n        return try decodeResult(WireMethod<%s, %s>.%s, named: method, from: json)\n", swiftStringLiteral(m.wire), m.params, m.result, escaped(m.member))
	}
	b.WriteString("    default:\n        return nil\n    }\n}\n\n")

	b.WriteString("/// Decodes a notification's params with the catalog handle for its name and\n")
	b.WriteString("/// returns them re-encoded, or nil for a notification the catalog does not\n")
	b.WriteString("/// declare.\n")
	b.WriteString("func decodeNotificationParams(method: String, json: Data) throws -> JSONValue? {\n")
	b.WriteString("    switch method {\n")
	fmt.Fprintf(&b, "    case %s:\n        return try decodeParams(WireNotification<NoParams>.initialized, named: method, from: json)\n", swiftStringLiteral(appwire.MethodInitialized))
	for _, n := range model.notifications {
		fmt.Fprintf(&b, "    case %s:\n        return try decodeParams(WireNotification<%s>.%s, named: method, from: json)\n", swiftStringLiteral(n.wire), n.params, escaped(n.member))
	}
	b.WriteString("    default:\n        return nil\n    }\n}\n\n")

	b.WriteString("/// Decodes a recorded thread snapshot as the generated Thread type and\n")
	b.WriteString("/// returns it re-encoded.\n")
	fmt.Fprintf(&b, "func decodeThreadSnapshot(json: Data) throws -> JSONValue {\n    try reencodedJSON(%s.self, from: json)\n}\n\n", model.reg.byType[reflect.TypeFor[appwire.Thread]()])

	// A file that imports Foundation and AppWireTypes names every generated
	// type in type position, where a name Foundation also declares is an
	// ambiguity error: a new SDK type that collides fails the test build
	// instead of a later app build.
	b.WriteString("/// Names every generated type where Foundation is also imported, so a name\n")
	b.WriteString("/// both declare fails to compile here first.\n")
	b.WriteString("func generatedTypeNamesAreUnambiguous() {\n")
	for _, name := range names {
		fmt.Fprintf(&b, "    let _: %s? = nil\n", name)
	}
	for _, union := range model.unions {
		fmt.Fprintf(&b, "    let _: %s? = nil\n", union.name)
	}
	for _, group := range model.constants {
		fmt.Fprintf(&b, "    let _: %s? = nil\n", group.name)
	}
	b.WriteString("}\n")
	return map[string]string{"WireConformanceCodecs.swift": b.String()}
}
