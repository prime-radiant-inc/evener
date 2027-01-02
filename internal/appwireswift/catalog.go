package main

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appwiregen"
)

type unionArm struct {
	caseName string
	typeName string
	goType   reflect.Type
	// discriminators are the arm's fixed string fields, sorted by JSON name.
	discriminators [][2]string
}

// unionModel is one method's union result: a Swift enum with a case per arm
// and an unknown case for an arm this client has never seen.
type unionModel struct {
	name   string
	method string
	arms   []unionArm
}

type catalogEntry struct {
	member  string
	wire    string
	params  string
	result  string
	summary string
}

// catalogModel is everything the Swift files are generated from.
type catalogModel struct {
	reg           *registry
	unions        []*unionModel
	methods       []catalogEntry
	notifications []catalogEntry
	constants     []*constantModel
}

// noParams is the hand-written Swift type for a method or notification that
// carries no fields.
const noParams = "NoParams"

// jsonValue is the hand-written Swift type for any JSON.
const jsonValue = "JSONValue"

var emptyParamsType = reflect.TypeFor[appwire.EmptyParams]()

// buildCatalog walks the same roots internal/appwirets does, plus the rest of
// appwiregen.UncataloguedRoots, and models every type they reach.
func buildCatalog() *catalogModel {
	reg := newRegistry()
	for _, v := range appwiregen.UncataloguedRoots() {
		reg.addRoot(v)
	}
	for _, e := range appwiregen.StringEnums {
		reg.addEnum(e.GoType)
	}
	// The steering kinds have no Go type of their own; TypeScript names their
	// union SteeringKind too.
	reg.addListedEnum("SteeringKind", nil, events.AllSteeringKinds)

	model := &catalogModel{reg: reg}
	unionNames := map[string]bool{}
	methodMembers := map[string]bool{}
	for _, m := range appwire.Methods {
		entry := catalogEntry{
			member:  uniqueName(identifierFromWire(m.Name, "method"), methodMembers, nil),
			wire:    m.Name,
			params:  reg.catalogType(m.Params),
			summary: m.Summary,
		}
		if arms, ok := appwire.MethodResultArms[m.Name]; ok {
			union := reg.union(m.Name, arms)
			if unionNames[union.name] {
				panic("appwireswift: two methods derive the union result name " + union.name)
			}
			unionNames[union.name] = true
			model.unions = append(model.unions, union)
			entry.result = union.name
		} else {
			entry.result = reg.catalogType(m.Result)
		}
		model.methods = append(model.methods, entry)
	}

	notificationMembers := map[string]bool{}
	for _, n := range appwire.Notifications {
		if n.Payload == nil {
			panic("appwireswift: notification " + n.Name + " declares no payload type")
		}
		model.notifications = append(model.notifications, catalogEntry{
			member:  uniqueName(identifierFromWire(n.Name, "notification"), notificationMembers, nil),
			wire:    n.Name,
			params:  reg.catalogType(n.Payload),
			summary: n.Summary,
		})
	}

	for name := range unionNames {
		if reg.structs[name] != nil || reg.enums[name] != nil {
			panic("appwireswift: union result name " + name + " collides with a generated type")
		}
	}
	for _, group := range constantGroups {
		if reg.structs[group.name] != nil || reg.enums[group.name] != nil || unionNames[group.name] || handwrittenSwiftNames[group.name] {
			panic("appwireswift: constant group name " + group.name + " collides with another AppWireTypes type")
		}
		model.constants = append(model.constants, buildConstantGroup(group))
	}
	reg.checkCustomJSON()
	return model
}

// addRoot registers a root value's struct type.
func (r *registry) addRoot(v any) {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	r.addStruct(t)
}

// catalogType registers a catalog entry's params, result or payload value and
// returns the Swift type a typed handle names for it.
func (r *registry) catalogType(v any) string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == emptyParamsType {
		r.addStruct(t)
		return noParams
	}
	if appwiregen.OpaqueResults[t] {
		if t.Kind() == reflect.Struct {
			r.addStruct(t)
		}
		return jsonValue
	}
	if t.Kind() != reflect.Struct {
		panic(fmt.Sprintf("appwireswift: catalog type %s is not a struct", t))
	}
	return r.addStruct(t)
}

// union models a method's union result from its arms, each discriminated by
// the fixed string fields appwire.StringDiscriminators declares for it.
func (r *registry) union(method string, arms []any) *unionModel {
	model := &unionModel{name: appwiregen.DeriveName(method, "Result"), method: method}
	seen := map[string]string{}
	caseNames := map[string]bool{}
	// Every arm is told apart by the same discriminator fields, so a frame
	// matches at most one arm.
	var keySet string
	for _, arm := range arms {
		t := reflect.TypeOf(arm)
		literals := appwire.StringDiscriminators[t]
		if len(literals) == 0 {
			panic(fmt.Sprintf("appwireswift: union arm %s of %s has no string discriminator to decode it by", t, method))
		}
		keys := slices.Sorted(maps.Keys(literals))
		if keySet == "" {
			keySet = strings.Join(keys, ",")
		} else if keySet != strings.Join(keys, ",") {
			panic(fmt.Sprintf("appwireswift: arms of %s are discriminated by different fields", method))
		}
		var discriminators [][2]string
		var signature []string
		for _, key := range keys {
			discriminators = append(discriminators, [2]string{key, literals[key]})
			signature = append(signature, key+"="+literals[key])
		}
		joined := strings.Join(signature, "&")
		if prev, ok := seen[joined]; ok {
			panic(fmt.Sprintf("appwireswift: arms %s and %s of %s share discriminators %s", prev, t.Name(), method, joined))
		}
		seen[joined] = t.Name()
		name := r.addStruct(t)
		model.arms = append(model.arms, unionArm{
			caseName:       uniqueName(identifierFromWire(name, "arm"), caseNames, map[string]bool{"unknown": true}),
			typeName:       name,
			goType:         t,
			discriminators: discriminators,
		})
	}
	return model
}
