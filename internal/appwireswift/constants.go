package main

import (
	"fmt"
	"reflect"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appwiregen"
)

var (
	appwirePackage = reflect.TypeFor[appwire.ErrorInfo]().PkgPath()
	eventsPackage  = reflect.TypeFor[events.SessionStartData]().PkgPath()
)

// agentPackage is the agent's own package. Its constants are read from
// source only, so the generator does not link the agent.
const agentPackage = "primeradiant.com/evener/agent"

// constantGroup gathers the untyped Go constants that name the values of a
// wire field Go types as a plain string or integer, so no generated enum
// carries them. Every untyped constant in pkgPath whose name has the prefix
// and the suffix joins the group, as a member named for the rest of its name.
type constantGroup struct {
	name    string
	pkgPath string
	prefix  string
	suffix  string
	doc     string
}

// constantGroups are the Swift-only constant groups, in emission order.
var constantGroups = []constantGroup{
	{name: "JSONRPCErrorCode", pkgPath: appwirePackage, prefix: "Code",
		doc: "The JSON-RPC error codes the hub answers with (appwire/errors.go `Code*`).\nBranch on `evenerErrorInfo` where it tells cases apart; unrelated errors share a code."},
	{name: "ThreadStatusType", pkgPath: appwirePackage, prefix: "ThreadStatus",
		doc: "Values of `ThreadStatus.type` (appwire `ThreadStatus*`)."},
	{name: "TurnStatus", pkgPath: appwirePackage, prefix: "TurnStatus",
		doc: "Values of `Turn.status` and `ThreadItem.status` (appwire `TurnStatus*`)."},
	{name: "BootGenerationToken", pkgPath: appwirePackage, suffix: "BootGeneration",
		doc: "Boot generation tokens that name no daemon boot (appwire `*BootGeneration`)."},
	{name: "ErrorCause", pkgPath: appwirePackage, suffix: "Cause",
		doc: "Values of `ErrorData.cause` (appwire `*Cause`)."},
	{name: "SteeringSource", pkgPath: eventsPackage, prefix: "SteeringSource",
		doc: "Values of `ThreadItem.source` on a steering item (agent/events `SteeringSource*`)."},
	{name: "AgentToolName", pkgPath: agentPackage, suffix: "ToolName",
		doc: "Tool names the agent keys behavior on, as `ThreadItem.toolName` carries them\n(package agent `*ToolName`)."},
}

// sharedConstant is one untyped Go integer constant emitted as a public Swift
// constant of its own rather than as a member of a grouping enum. doc states
// the value's unit and what it bounds.
type sharedConstant struct {
	pkgPath string
	goName  string
	doc     string
}

// sharedConstants are the standalone Go constants in WireConstants.swift, in
// emission order.
var sharedConstants = []sharedConstant{
	{
		pkgPath: appwirePackage,
		goName:  "MaxIntentRunes",
		doc:     "The wire's bound on a session's latest tool intent, counted in Unicode code points.",
	},
}

// sharedConstantModel is one emitted standalone Swift constant, in the same
// representation as a constant group's member.
type sharedConstantModel = constantMember

type constantMember struct {
	member string
	// value is a string's contents, or an integer's decimal text.
	value string
	doc   string
}

// constantModel is one emitted constant group: a caseless Swift enum of
// static String or Int members.
type constantModel struct {
	name     string
	doc      string
	isString bool
	members  []constantMember
}

// buildConstantGroup reads group's constants from Go source. It panics when
// none match, since then Go renamed or removed values the Swift relies on, and
// when strings and integers are mixed, since the group has no single type.
func buildConstantGroup(group constantGroup) *constantModel {
	model := &constantModel{name: group.name, doc: group.doc}
	used := map[string]bool{}
	for _, constant := range appwiregen.UntypedConstants(group.pkgPath) {
		stem, ok := strings.CutPrefix(constant.Name, group.prefix)
		if !ok {
			continue
		}
		if stem, ok = strings.CutSuffix(stem, group.suffix); !ok || stem == "" {
			continue
		}
		if len(model.members) == 0 {
			model.isString = constant.IsString
		} else if model.isString != constant.IsString {
			panic(fmt.Sprintf("appwireswift: constant group %s mixes strings and integers at %s", group.name, constant.Name))
		}
		model.members = append(model.members, constantMember{
			member: uniqueName(identifierFromWire(stem, "constant"), used, nil),
			value:  constant.Value,
			doc:    constant.Doc,
		})
	}
	if len(model.members) == 0 {
		panic(fmt.Sprintf("appwireswift: constant group %s matches no untyped constant in %s", group.name, group.pkgPath))
	}
	return model
}

// emitConstantGroup renders a constant group as a caseless Swift enum, so it
// names values without being a type a value can have.
func emitConstantGroup(model *constantModel) string {
	var b strings.Builder
	writeDoc(&b, "", model.doc)
	fmt.Fprintf(&b, "public enum %s {\n", model.name)
	for _, m := range model.members {
		writeDoc(&b, "    ", m.doc)
		if model.isString {
			fmt.Fprintf(&b, "    public static let %s: String = %s\n", escaped(m.member), swiftStringLiteral(m.value))
		} else {
			fmt.Fprintf(&b, "    public static let %s: Int = %s\n", escaped(m.member), m.value)
		}
	}
	b.WriteString("}\n")
	return b.String()
}

// buildSharedConstant reads constant's value from Go source. It panics when Go
// no longer declares it as an untyped integer constant, since the Swift
// constant would otherwise carry a stale or invented value.
func buildSharedConstant(constant sharedConstant) *sharedConstantModel {
	for _, candidate := range appwiregen.UntypedConstants(constant.pkgPath) {
		if candidate.Name != constant.goName {
			continue
		}
		if candidate.IsString {
			panic(fmt.Sprintf("appwireswift: shared constant %s is a string, not an integer", constant.goName))
		}
		return &sharedConstantModel{
			member: identifierFromWire(constant.goName, "constant"),
			value:  candidate.Value,
			doc:    constant.doc,
		}
	}
	panic(fmt.Sprintf("appwireswift: shared constant %s not found in %s", constant.goName, constant.pkgPath))
}

// emitSharedConstant renders one standalone Swift constant.
func emitSharedConstant(model *sharedConstantModel) string {
	var b strings.Builder
	writeDoc(&b, "", model.doc)
	fmt.Fprintf(&b, "public let %s: Int = %s\n", escaped(model.member), model.value)
	return b.String()
}
