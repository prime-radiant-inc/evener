package appwiregen

import (
	"encoding/json"
	"reflect"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
)

// Go types reachable from the catalog that implement their own JSON encoding
// or decoding. Reflection sees only the struct, so each one is accounted for
// here with what its method does to the wire shape, and a generator that reads
// the struct stops when a reachable type gains a method this file does not
// mention.

// ShapePreservingJSON lists custom marshalers whose wire shape is the plain
// struct's, so the shape reflection reports is already right: each either only
// validates on decode, or only writes an empty array (or object) where the
// plain struct would write null.
var ShapePreservingJSON = map[reflect.Type]string{
	reflect.TypeFor[appwire.VoicePresentationContext](): "decode only rejects invalid UTF-8",
	reflect.TypeFor[appwire.ThreadTurnsListParams]():    "decode only rejects unknown fields",
	reflect.TypeFor[appwire.NavigationReadParams]():     "decode only validates base and version",
	reflect.TypeFor[appwire.NavigationMutation]():       "encode writes nil targets as []",
	reflect.TypeFor[appwire.InputItem]():                "decode only rejects extra fields on skill and command items, which an omitempty encoding never writes",
	reflect.TypeFor[appwire.SessionOperationRequest]():  "decode only rejects unknown fields and validates",
	reflect.TypeFor[appwire.SessionControlRequest]():    "decode only rejects unknown fields and validates",
	reflect.TypeFor[appwire.SessionStopRequest]():       "decode only rejects unknown fields and validates",
	reflect.TypeFor[appwire.SessionActivityContext]():   "encode writes nil ancestors as []",
	reflect.TypeFor[appwire.SessionActivityPage]():      "encode writes nil issues as []",
	reflect.TypeFor[appwire.SessionDelegatesResponse](): "encode writes nil delegates as []",
	reflect.TypeFor[appwire.SessionJobsResponse]():      "encode writes nil jobs as []",
	reflect.TypeFor[appwire.SessionWatchesResponse]():   "encode writes nil watches as []",
	// The resolve request is a human-only procedure: decode rejects the
	// actor metadata nothing on this wire ever writes, so the struct's three
	// fields are the whole wire shape.
	reflect.TypeFor[appwire.ACPPermissionResolveParams](): "decode only rejects unknown fields",
	reflect.TypeFor[hubapi.NavigationEntityRecord]():      "decode only rejects unknown fields and trailing JSON",
	reflect.TypeFor[hubapi.NavigationOrderContainer]():    "decode only rejects unknown fields and trailing JSON",
	reflect.TypeFor[hubapi.NavigationDelta]():             "encode writes nil arrays as []",
	// NavigationSnapshot also writes nil metadata as {}.
	reflect.TypeFor[hubapi.NavigationSnapshot](): "encode writes nil arrays as [] and nil metadata as {}",
	// LaunchConfigLayer writes modelFallbacks whenever it is non-nil, even
	// empty; OmittedOnlyWhenNil keeps that.
	reflect.TypeFor[appwire.LaunchConfigLayer](): "encode writes a non-nil empty modelFallbacks",
	// ThreadReadParams carries windowTransfer, a json:"-" field; its
	// WireExtraFields entry adds the field back.
	reflect.TypeFor[appwire.ThreadReadParams](): "encode and decode add windowTransfer",
}

// ExtraKeysJSON lists custom marshalers that write the plain struct's fields
// plus keys the struct does not name. A generated type reads the named fields
// and ignores the rest, as it ignores any unknown member; a client that needs
// the other keys decodes the same JSON again as the type that names them.
var ExtraKeysJSON = map[reflect.Type]string{
	reflect.TypeFor[appwire.ThreadStartPartialErrorData](): "encode adds the original refusal's other data keys; decode them as that refusal's own error data type",
}

// OmittedOnlyWhenNil names, by type and JSON name, the fields a custom
// marshaler leaves out only when nil, whatever their tag says.
var OmittedOnlyWhenNil = map[reflect.Type]map[string]bool{
	// An empty list is a decision, and Go writes it.
	reflect.TypeFor[appwire.LaunchConfigLayer](): {"modelFallbacks": true},
}

// ValueDependentJSON lists types whose wire shape depends on a field's value,
// which no field rule can say. A generated client writes their encoding by
// hand; the types their fields use are still generated.
var ValueDependentJSON = map[reflect.Type]bool{
	// Writes only the fields its kind permits, and the revision for every
	// kind but the wildcard, even when the revision is zero.
	reflect.TypeFor[appwire.NavigationInvalidationTarget](): true,
}

// OpaqueResults are catalog result types whose Go declaration says nothing
// about the payload, so a generator types those methods' results as any JSON.
var OpaqueResults = map[reflect.Type]bool{
	// The forwarded method's own result, passed through verbatim.
	reflect.TypeFor[appwire.HostForwardedResult](): true,
	reflect.TypeFor[json.RawMessage]():             true,
}

// isNavigationArray reports whether t is an instantiation of
// hubapi.NavigationArray, whose MarshalJSON writes nil as [].
func isNavigationArray(t reflect.Type) bool {
	return t.PkgPath() == reflect.TypeFor[hubapi.Source]().PkgPath() && strings.HasPrefix(t.Name(), "NavigationArray[")
}

// threadReadExtraFields is what ThreadReadParams.MarshalJSON writes beyond the
// struct's JSON-visible fields.
type threadReadExtraFields struct {
	// Only a hub sends windowTransfer; clients must not.
	WindowTransfer *appwire.ThreadWindowTransfer `json:"windowTransfer,omitempty"` //nolint:tagliatelle // the wire name ThreadReadParams.MarshalJSON writes
}

// WireExtraFields adds the fields a custom marshaler writes beyond the
// struct's own JSON-visible fields. The value is a struct whose fields are the
// extra wire fields.
var WireExtraFields = map[reflect.Type]reflect.Type{
	reflect.TypeFor[appwire.ThreadReadParams](): reflect.TypeFor[threadReadExtraFields](),
}

// JSONFieldsWithExtras returns t's JSON-visible fields plus the fields a
// custom marshaler adds (WireExtraFields), which follow t's own; an extra
// struct may name a type with its own extras. The shared walker resolves
// encoding/json's rules for everything; this hook only appends.
func JSONFieldsWithExtras(t reflect.Type) []WireField {
	fields := WireFields(t)
	if extra, ok := WireExtraFields[t]; ok {
		for _, ef := range JSONFieldsWithExtras(extra) {
			ef.Index = append([]int{t.NumField()}, ef.Index...)
			fields = append(fields, ef)
		}
	}
	return fields
}

// customJSONMethods are the method names through which a Go type takes over
// its own JSON, in encoding/json and encoding/json/v2.
var customJSONMethods = []string{"MarshalJSON", "UnmarshalJSON", "MarshalJSONTo", "UnmarshalJSONFrom", "MarshalText", "UnmarshalText"}

// CustomJSONMethod returns the first custom JSON method t or *t declares, or
// "" when it has none.
func CustomJSONMethod(t reflect.Type) string {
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

// AccountedCustomJSON reports whether t's custom JSON method is one whose
// effect on the wire shape is known: listed in this file, or json.RawMessage
// and time.Time, which generators map by name.
func AccountedCustomJSON(t reflect.Type) bool {
	_, shapePreserving := ShapePreservingJSON[t]
	_, extraKeys := ExtraKeysJSON[t]
	return shapePreserving || extraKeys || ValueDependentJSON[t] || isNavigationArray(t) ||
		t == reflect.TypeFor[json.RawMessage]() || t == reflect.TypeFor[time.Time]()
}
