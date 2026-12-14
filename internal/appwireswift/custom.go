package main

import (
	"fmt"
	"reflect"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/internal/appwiregen"
)

// Go types reachable from the catalog that implement their own JSON encoding
// or decoding. Reflection sees only the struct, so each one is accounted for
// here with what its method does to the wire shape, and checkCustomJSON stops
// generation when a reachable type gains a method this file does not mention. The conformance corpus then proves the
// generated Swift agrees with Go's own output for every one of them.

// shapePreservingJSON lists custom marshalers whose wire shape is the plain
// struct's, so the generated type is already right: each either only
// validates on decode, or only writes an empty array (or object) where the
// plain struct would write null, which is what Swift's single empty value
// always writes.
var shapePreservingJSON = map[reflect.Type]string{
	reflect.TypeFor[appwire.VoicePresentationContext](): "decode only rejects invalid UTF-8",
	reflect.TypeFor[appwire.ThreadTurnsListParams]():    "decode only rejects unknown fields",
	reflect.TypeFor[appwire.NavigationReadParams]():     "decode only validates base and version",
	reflect.TypeFor[appwire.NavigationMutation]():       "encode writes nil targets as []",
	reflect.TypeFor[appwire.InputItem]():                "decode only rejects extra fields on skill and command items, which Swift's omitempty encoding never writes",
	reflect.TypeFor[appwire.SessionOperationRequest]():  "decode only rejects unknown fields and validates",
	reflect.TypeFor[appwire.SessionControlRequest]():    "decode only rejects unknown fields and validates",
	reflect.TypeFor[appwire.SessionStopRequest]():       "decode only rejects unknown fields and validates",
	reflect.TypeFor[appwire.SessionActivityContext]():   "encode writes nil ancestors as []",
	reflect.TypeFor[appwire.SessionActivityPage]():      "encode writes nil issues as []",
	reflect.TypeFor[appwire.SessionDelegatesResponse](): "encode writes nil delegates as []",
	reflect.TypeFor[appwire.SessionJobsResponse]():      "encode writes nil jobs as []",
	reflect.TypeFor[appwire.SessionWatchesResponse]():   "encode writes nil watches as []",
	// The resolve request is a human-only procedure: decode rejects the
	// actor metadata nothing on this wire ever writes, so the generated
	// three-field type is the whole wire shape.
	reflect.TypeFor[appwire.ACPPermissionResolveParams](): "decode only rejects unknown fields",
	reflect.TypeFor[hubapi.NavigationEntityRecord]():      "decode only rejects unknown fields and trailing JSON",
	reflect.TypeFor[hubapi.NavigationOrderContainer]():    "decode only rejects unknown fields and trailing JSON",
	reflect.TypeFor[hubapi.NavigationDelta]():             "encode writes nil arrays as []",
	// NavigationSnapshot also writes nil metadata as {}; fieldOverrides gives
	// the Swift field that zero value.
	reflect.TypeFor[hubapi.NavigationSnapshot](): "encode writes nil arrays as [] and nil metadata as {}",
	// LaunchConfigLayer writes modelFallbacks whenever it is non-nil, even
	// empty; fieldOverrides makes the Swift field Optional to keep that.
	reflect.TypeFor[appwire.LaunchConfigLayer](): "encode writes a non-nil empty modelFallbacks",
	// ThreadReadParams carries windowTransfer, a json:"-" field; its
	// wireExtraFields entry adds the field to the generated type.
	reflect.TypeFor[appwire.ThreadReadParams](): "encode and decode add windowTransfer",
}

// extraKeysJSON lists custom marshalers that write the plain struct's fields
// plus keys the struct does not name. The generated type reads the named
// fields and ignores the rest, as every generated type ignores an unknown
// member; a client that needs the other keys decodes the same JSON again as
// the type that names them. The corpus covers the plain fields only.
var extraKeysJSON = map[reflect.Type]string{
	reflect.TypeFor[appwire.ThreadStartPartialErrorData](): "encode adds the original refusal's other data keys; decode them as that refusal's own error data type",
}

// isNavigationArray reports whether t is an instantiation of
// hubapi.NavigationArray, whose MarshalJSON writes nil as [] — exactly what a
// Swift array always writes.
func isNavigationArray(t reflect.Type) bool {
	return t.PkgPath() == reflect.TypeFor[hubapi.Source]().PkgPath() && strings.HasPrefix(t.Name(), "NavigationArray[")
}

// wireExtraFields adds the fields a custom marshaler writes beyond the
// struct's own JSON-visible fields. The value is a struct whose fields are the
// extra wire fields.
var wireExtraFields = map[reflect.Type]reflect.Type{
	reflect.TypeFor[appwire.ThreadReadParams](): reflect.TypeFor[struct {
		WindowTransfer *appwire.ThreadWindowTransfer `json:"windowTransfer,omitempty"` //nolint:tagliatelle // the wire name ThreadReadParams.MarshalJSON writes
	}](),
}

// jsonFieldsWithExtras returns t's JSON-visible fields plus the fields a
// custom marshaler adds (wireExtraFields), which follow t's own; an extra
// struct may name a type with its own extras. The shared walker resolves
// encoding/json's rules for everything; this hook only appends.
func jsonFieldsWithExtras(t reflect.Type) []appwiregen.WireField {
	fields := appwiregen.WireFields(t)
	if extra, ok := wireExtraFields[t]; ok {
		for _, ef := range jsonFieldsWithExtras(extra) {
			// The json:"-" field this stands in for documents itself as
			// absent from the client schema, which is no longer true here, so
			// the extra field carries no doc comment.
			ef.Index = append([]int{t.NumField()}, ef.Index...)
			fields = append(fields, ef)
		}
	}
	return fields
}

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

// handwrittenTypes are written by hand under Sources/AppWireTypes/Handwritten
// because their wire shape depends on a field's value, which no field rule
// can say. The generator emits no type for them but still emits the types
// their fields use, and the conformance corpus covers them with valid values.
var handwrittenTypes = map[reflect.Type]bool{
	// Writes only the fields its kind permits, and the revision for every
	// kind but the wildcard, even when the revision is zero.
	reflect.TypeFor[appwire.NavigationInvalidationTarget](): true,
}

// customJSONMethods are the method names through which a Go type takes over
// its own JSON, in encoding/json and encoding/json/v2.
var customJSONMethods = []string{"MarshalJSON", "UnmarshalJSON", "MarshalJSONTo", "UnmarshalJSONFrom", "MarshalText", "UnmarshalText"}

// customJSONMethod returns the first custom JSON method t or *t declares, or
// "" when it has none.
func customJSONMethod(t reflect.Type) string {
	for _, name := range customJSONMethods {
		if _, ok := t.MethodByName(name); ok {
			return name
		}
		if t.Kind() != reflect.Pointer && t.Kind() != reflect.Interface {
			if _, ok := reflect.PointerTo(t).MethodByName(name); ok {
				return name
			}
		}
	}
	return ""
}

// accountedCustomJSON reports whether this file says how t's custom JSON
// method shapes the wire.
func accountedCustomJSON(t reflect.Type) bool {
	_, shapePreserving := shapePreservingJSON[t]
	_, extraKeys := extraKeysJSON[t]
	return shapePreserving || extraKeys || handwrittenTypes[t] || isNavigationArray(t) || t == rawMessageType || t == timeTimeType
}

// checkCustomJSON panics when a type the catalog reaches has a custom JSON
// method this file does not account for, since its generated shape could
// silently disagree with what Go writes.
func (r *registry) checkCustomJSON() {
	for t := range r.seen {
		if method := customJSONMethod(t); method != "" && !accountedCustomJSON(t) {
			panic(fmt.Sprintf("appwireswift: %s declares %s; say in custom.go how it shapes the wire before generating Swift for it", appwiregen.TypeIdentity(t), method))
		}
	}
}

// opaqueResults are catalog result types whose Go declaration says nothing
// about the payload. The Swift catalog types those methods' results as
// JSONValue.
var opaqueResults = map[reflect.Type]bool{
	// The forwarded method's own result, passed through verbatim.
	reflect.TypeFor[appwire.HostForwardedResult](): true,
	rawMessageType: true,
}
