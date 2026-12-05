package main

import (
	"fmt"
	"sort"
	"strings"

	"primeradiant.com/evener/appwire"
)

// emitUnion renders a method's union result as a Swift enum. Decoding reads
// the discriminator fields and picks the one arm whose literals they match;
// anything else is kept whole as unknown, so a hub newer than this client
// still decodes.
func emitUnion(model *unionModel) string {
	var b strings.Builder
	fmt.Fprintf(&b, "/// The result of `%s`: exactly one arm, told apart by its discriminator fields.\n", model.method)
	fmt.Fprintf(&b, "public enum %s: Codable, Hashable, Sendable {\n", model.name)
	for _, arm := range model.arms {
		fmt.Fprintf(&b, "    case %s(%s)\n", escaped(arm.caseName), arm.typeName)
	}
	b.WriteString("    /// An arm this client does not know, kept as the JSON it arrived as.\n")
	b.WriteString("    case unknown(JSONValue)\n\n")

	b.WriteString("    public init(from decoder: any Decoder) throws {\n")
	b.WriteString("        let probe: KeyedDecodingContainer<WireCodingKey>? = try? decoder.container(keyedBy: WireCodingKey.self)\n")
	var keys []string
	for _, d := range model.arms[0].discriminators {
		keys = append(keys, d[0])
	}
	for _, key := range keys {
		fmt.Fprintf(&b, "        let %s: String? = try? probe?.decodeIfPresent(String.self, forKey: WireCodingKey(%s))\n", escaped(identifierFromWire(key, "discriminator")), swiftStringLiteral(key))
	}
	for i, arm := range model.arms {
		var conditions []string
		for _, d := range arm.discriminators {
			conditions = append(conditions, fmt.Sprintf("%s == %s", escaped(identifierFromWire(d[0], "discriminator")), swiftStringLiteral(d[1])))
		}
		keyword := "if"
		if i > 0 {
			keyword = "} else if"
		}
		fmt.Fprintf(&b, "        %s %s {\n", keyword, strings.Join(conditions, ", "))
		fmt.Fprintf(&b, "            self = .%s(try %s(from: decoder))\n", escaped(arm.caseName), arm.typeName)
	}
	b.WriteString("        } else {\n")
	b.WriteString("            self = .unknown(try JSONValue(from: decoder))\n")
	b.WriteString("        }\n")
	b.WriteString("    }\n\n")

	b.WriteString("    public func encode(to encoder: any Encoder) throws {\n")
	b.WriteString("        switch self {\n")
	for _, arm := range model.arms {
		fmt.Fprintf(&b, "        case .%s(let value):\n            try value.encode(to: encoder)\n", escaped(arm.caseName))
	}
	b.WriteString("        case .unknown(let value):\n            try value.encode(to: encoder)\n")
	b.WriteString("        }\n")
	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String()
}

// emitCatalogFile renders the typed method and notification handles and the
// protocol version.
func emitCatalogFile(model *catalogModel) string {
	var b strings.Builder
	b.WriteString(generatedHeader)
	b.WriteString("\n")
	b.WriteString("/// Facts about the protocol itself.\n")
	b.WriteString("public enum WireProtocol {\n")
	b.WriteString("    /// The protocol version `initialize` must name; the hub requires an exact match.\n")
	fmt.Fprintf(&b, "    public static let version: String = %s\n", swiftStringLiteral(appwire.ProtocolVersion))
	b.WriteString("\n    /// Mutations safe to resend unchanged: each carries a clientMutationId, and the\n")
	b.WriteString("    /// hub's dedup on admission makes a raced resend a replay no-op.\n")
	writeStringList(&b, "retrySafeMutationMethods", appwire.RetrySafeMutationMethods)
	b.WriteString("\n    /// Methods `evener/host/request` may forward, matched by exact name.\n")
	writeStringList(&b, "hostRequestMethods", appwire.HostRequestMethodNames())
	b.WriteString("}\n")
	for _, m := range model.methods {
		b.WriteString("\n")
		fmt.Fprintf(&b, "extension WireMethod where Params == %s, Result == %s {\n", m.params, m.result)
		writeDoc(&b, "    ", m.summary)
		fmt.Fprintf(&b, "    public static var %s: WireMethod<%s, %s> { WireMethod<%s, %s>(%s) }\n", escaped(m.member), m.params, m.result, m.params, m.result, swiftStringLiteral(m.wire))
		b.WriteString("}\n")
	}
	b.WriteString("\n")
	b.WriteString("extension WireNotification where Params == NoParams {\n")
	b.WriteString("    /// The client's own handshake notification, sent once after `initialize` succeeds.\n")
	fmt.Fprintf(&b, "    public static var initialized: WireNotification<NoParams> { WireNotification<NoParams>(%s) }\n", swiftStringLiteral(appwire.MethodInitialized))
	b.WriteString("}\n")
	for _, n := range model.notifications {
		b.WriteString("\n")
		fmt.Fprintf(&b, "extension WireNotification where Params == %s {\n", n.params)
		writeDoc(&b, "    ", n.summary)
		fmt.Fprintf(&b, "    public static var %s: WireNotification<%s> { WireNotification<%s>(%s) }\n", escaped(n.member), n.params, n.params, swiftStringLiteral(n.wire))
		b.WriteString("}\n")
	}
	return b.String()
}

func writeStringList(b *strings.Builder, name string, values []string) {
	fmt.Fprintf(b, "    public static let %s: [String] = [\n", name)
	for _, value := range values {
		fmt.Fprintf(b, "        %s,\n", swiftStringLiteral(value))
	}
	b.WriteString("    ]\n")
}

// sourceFiles renders the Swift sources for Sources/AppWireTypes/Generated,
// keyed by file name. Structs are grouped into one file per initial letter so
// adding a type changes one file.
func sourceFiles(model *catalogModel) map[string]string {
	files := map[string]string{}
	reg := model.reg

	structNames := make([]string, 0, len(reg.structs))
	for name := range reg.structs {
		structNames = append(structNames, name)
	}
	sort.Strings(structNames)
	groups := map[string][]string{}
	for _, name := range structNames {
		letter := strings.ToUpper(name[:1])
		groups[letter] = append(groups[letter], name)
	}
	for letter, names := range groups {
		var b strings.Builder
		b.WriteString(generatedHeader)
		b.WriteString("\nimport Foundation\n")
		for _, name := range names {
			b.WriteString("\n")
			b.WriteString(emitStruct(reg.structs[name]))
		}
		files["WireTypes"+letter+".swift"] = b.String()
	}

	enumNames := make([]string, 0, len(reg.enums))
	for name := range reg.enums {
		enumNames = append(enumNames, name)
	}
	sort.Strings(enumNames)
	var enums strings.Builder
	enums.WriteString(generatedHeader)
	for _, name := range enumNames {
		enums.WriteString("\n")
		enums.WriteString(emitEnum(reg.enums[name]))
	}
	files["WireEnums.swift"] = enums.String()

	var unions strings.Builder
	unions.WriteString(generatedHeader)
	for _, union := range model.unions {
		unions.WriteString("\n")
		unions.WriteString(emitUnion(union))
	}
	files["WireResults.swift"] = unions.String()

	var constants strings.Builder
	constants.WriteString(generatedHeader)
	for _, group := range model.constants {
		constants.WriteString("\n")
		constants.WriteString(emitConstantGroup(group))
	}
	files["WireConstants.swift"] = constants.String()

	files["WireCatalog.swift"] = emitCatalogFile(model)
	if reg.anyBoxed() {
		files["WireBox.swift"] = generatedHeader + "\n" + wireBoxSource
	}
	return files
}

func (r *registry) anyBoxed() bool {
	for _, model := range r.structs {
		for _, f := range model.fields {
			if f.boxed {
				return true
			}
		}
	}
	return false
}

// wireBoxSource is emitted only when some field is boxed.
const wireBoxSource = `/// Holds a value out of line so a wire type can contain itself through an
/// Optional, which Swift would otherwise store inline and size infinitely.
/// A box is never mutated in place: setting the field makes a new box, so the
/// containing struct keeps value semantics.
final class WireBox<Value: Hashable & Sendable>: Hashable, Sendable {
    let value: Value

    init(_ value: Value) {
        self.value = value
    }

    static func == (lhs: WireBox<Value>, rhs: WireBox<Value>) -> Bool {
        lhs.value == rhs.value
    }

    func hash(into hasher: inout Hasher) {
        hasher.combine(value)
    }
}
`
