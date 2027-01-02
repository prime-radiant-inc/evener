package main

import (
	"fmt"
	"reflect"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/internal/appwiregen"
)

// What Swift generation does with the custom JSON encodings appwiregen
// accounts for. The conformance corpus proves the generated Swift agrees with
// Go's own output for every one of them.

// fieldOverrides adjusts single generated fields, keyed by JSON name, where a
// custom marshaler writes something other than the plain field would.
var fieldOverrides = map[reflect.Type]map[string]func(*fieldModel){
	reflect.TypeFor[appwire.LaunchConfigLayer](): {
		// Omitted only when nil: an empty list is a decision, and Go writes it.
		"modelFallbacks": func(f *fieldModel) {
			f.optional = true
			f.omit = omitEmpty
		},
	},
	reflect.TypeFor[hubapi.NavigationSnapshot](): {
		"metadata": func(f *fieldModel) { f.zeroOverride = ".object([:])" },
	},
}

// handwrittenTypes are the value-dependent encodings, written by hand under
// Sources/AppWireTypes/Handwritten. The generator emits no type for them but
// still emits the types their fields use, and the conformance corpus covers
// them with valid values.
var handwrittenTypes = appwiregen.ValueDependentJSON

// checkCustomJSON panics when a type the catalog reaches has a custom JSON
// method appwiregen does not account for, since its generated shape could
// silently disagree with what Go writes.
func (r *registry) checkCustomJSON() {
	for t := range r.seen {
		if method := appwiregen.CustomJSONMethod(t); method != "" && !appwiregen.AccountedCustomJSON(t) {
			panic(fmt.Sprintf("appwireswift: %s declares %s; say in appwiregen/customjson.go how it shapes the wire before generating Swift for it", appwiregen.TypeIdentity(t), method))
		}
	}
}
