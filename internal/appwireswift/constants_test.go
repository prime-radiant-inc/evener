package main

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

func constantGroupNamed(t *testing.T, model *catalogModel, name string) *constantModel {
	t.Helper()
	index := slices.IndexFunc(model.constants, func(c *constantModel) bool { return c.name == name })
	if index < 0 {
		t.Fatalf("no generated constant group %s", name)
	}
	return model.constants[index]
}

func memberValue(group *constantModel, member string) (string, bool) {
	index := slices.IndexFunc(group.members, func(m constantMember) bool { return m.member == member })
	if index < 0 {
		return "", false
	}
	return group.members[index].value, true
}

// Each group carries exactly what Go declares: the members are named after
// the Go constants with the group's affix removed, and their values are Go's.
func TestConstantGroupsCarryGoValues(t *testing.T) {
	model := buildCatalog()
	cases := []struct {
		group, member, want string
		isString            bool
	}{
		{"JSONRPCErrorCode", "invalidRequest", strconv.Itoa(appwire.CodeInvalidRequest), false},
		{"JSONRPCErrorCode", "methodNotFound", strconv.Itoa(appwire.CodeMethodNotFound), false},
		{"JSONRPCErrorCode", "invalidParams", strconv.Itoa(appwire.CodeInvalidParams), false},
		{"JSONRPCErrorCode", "conflict", strconv.Itoa(appwire.CodeConflict), false},
		{"ThreadStatusType", "idle", appwire.ThreadStatusIdle, true},
		{"ThreadStatusType", "systemError", appwire.ThreadStatusSystemError, true},
		{"ThreadStatusType", "restartRequired", appwire.ThreadStatusRestartRequired, true},
		{"TurnStatus", "inProgress", appwire.TurnStatusInProgress, true},
		{"TurnStatus", "interrupted", appwire.TurnStatusInterrupted, true},
		{"BootGenerationToken", "daemonless", appwire.DaemonlessBootGeneration, true},
		{"BootGenerationToken", "unknownOwner", appwire.UnknownOwnerBootGeneration, true},
		{"ErrorCause", "journaledRejection", appwire.JournaledRejectionCause, true},
		{"SteeringSource", "user", events.SteeringSourceUser, true},
		{"SteeringSource", "parent", events.SteeringSourceParent, true},
	}
	for _, c := range cases {
		group := constantGroupNamed(t, model, c.group)
		if group.isString != c.isString {
			t.Errorf("%s isString = %v, want %v", c.group, group.isString, c.isString)
		}
		if got, ok := memberValue(group, c.member); !ok || got != c.want {
			t.Errorf("%s.%s = %q (present %v), want %q", c.group, c.member, got, ok, c.want)
		}
	}
	// The ask_user tool's name is unexported in package agent, so its value
	// cannot be named here; the group must still find it.
	if value, ok := memberValue(constantGroupNamed(t, model, "AgentToolName"), "askUser"); !ok || value == "" {
		t.Fatalf("AgentToolName.askUser = %q (present %v), want the agent's tool name", value, ok)
	}
	for _, group := range model.constants {
		if len(group.members) == 0 {
			t.Errorf("constant group %s is empty", group.name)
		}
	}
}

// A group that matches no Go constant means Go renamed or removed what the
// Swift relies on, and a group mixing strings and integers has no single Swift
// type; either stops generation.
func TestConstantGroupRefusesEmptyAndMixedGroups(t *testing.T) {
	for _, group := range []constantGroup{
		{name: "Nothing", pkgPath: appwirePackage, prefix: "NoGoConstantStartsWithThis"},
		{name: "Everything", pkgPath: appwirePackage},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("group %s generated without a panic", group.name)
				}
			}()
			buildConstantGroup(group)
		}()
	}
}

func TestEmitConstantGroupDeclaresTypedStatics(t *testing.T) {
	source := emitConstantGroup(&constantModel{
		name: "Codes",
		members: []constantMember{
			{member: "negative", value: "-32600"},
			{member: "default", value: "7"},
		},
	})
	for _, want := range []string{
		"public enum Codes {",
		"public static let negative: Int = -32600",
		"public static let `default`: Int = 7",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("emitted group lacks %q:\n%s", want, source)
		}
	}
	words := emitConstantGroup(&constantModel{name: "Words", isString: true, members: []constantMember{{member: "quoted", value: `a"b`}}})
	if !strings.Contains(words, `public static let quoted: String = "a\"b"`) {
		t.Errorf("emitted string group is wrong:\n%s", words)
	}
}

// A standalone shared constant in WireConstants.swift carries Go's own value,
// so the Swift client enforces the wire's bound rather than a copy of it.
func TestWireConstantsEmitMaxIntentRunesWithGoValue(t *testing.T) {
	source := generate().sources["WireConstants.swift"]
	want := "public let maxIntentRunes: Int = " + strconv.Itoa(appwire.MaxIntentRunes) + "\n"
	if !strings.Contains(source, want) {
		t.Fatalf("WireConstants.swift lacks %q", want)
	}
}

// declaresNone finds a declaration named none in Swift source: a static
// member, an enum case, or a property, backticked or not.
var declaresNone = regexp.MustCompile("(?m)\\b(case|let|var)\\s+`?none`?\\b")

func TestDeclaresNoneFindsEveryDeclarationForm(t *testing.T) {
	for _, source := range []string{
		"    public static let none: RetryDisposition = RetryDisposition(rawValue: \"none\")",
		"    case none(JSONValue)",
		"    public var `none`: String",
	} {
		if !declaresNone.MatchString(source) {
			t.Errorf("declaresNone missed %q", source)
		}
	}
	if declaresNone.MatchString(`    public static let noneValue: RetryDisposition = RetryDisposition(rawValue: "none")`) {
		t.Error("declaresNone matched noneValue")
	}
}

// Wherever a generated member is held in an Optional, a member named none
// would lose to Optional.none, so no generated file declares one: not an
// open enum value, a union case, a constant, or a property.
func TestGeneratedOutputDeclaresNoMemberNamedNone(t *testing.T) {
	out := generate()
	for _, files := range []map[string]string{out.sources, out.testSources} {
		for name, source := range files {
			if match := declaresNone.FindString(source); match != "" {
				t.Errorf("%s declares a member named none: %q", name, match)
			}
		}
	}
}
