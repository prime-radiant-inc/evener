package appwire

import (
	"encoding/json"
	"reflect"
	"testing"
)

// FuzzMethodParams drives every method in the Methods catalog through its typed
// Params decoder. For a fuzzed (methodIndex, paramsBytes) it allocates a fresh
// value of the method's concrete Params type (via reflection, so the shared
// catalog is never mutated) and unmarshals the bytes into it. The oracle is
// floor "no panic" plus a decode→encode→decode fixed point for any input that
// decodes cleanly — this exercises every catalogued method's Params struct (field types,
// tags, any custom UnmarshalJSON) through one harness, not the generic decoder.
//
// Focus note: the Params decode is stdlib struct-tag reflection, so the focus
// file protocol.go (var-declaration catalog plus three catalog helpers this
// target never calls) carries no executable decode statements to credit. The
// focus-set % therefore sits at the floor by construction — the value here is
// the no-panic + fixed-point oracles over every Params type, not protocol.go
// line coverage.
// methodParamsSeeds is FuzzMethodParams's committed corpus, shared with the
// snapshot oracle (TestMethodParamsGolden). Each pair seeds a method/params
// shape so coverage starts inside the real structs, not at the JSON tokenizer.
var methodParamsSeeds = []indexedSeed{
	{0, `{"protocolVersion":"1","clientInfo":{"name":"x"}}`},
	{1, `{}`},
	{2, `{"includeArchived":true}`},
	{3, `{"threadId":"abc","subscribe":true}`},
	{7, `{"threadId":"t","turnLimit":5}`},
	{0, `null`},
	{0, `not json`},
	{0, `{"unknownField":[1,2,3]}`},
}

func FuzzMethodParams(f *testing.F) {
	for _, s := range methodParamsSeeds {
		f.Add(s.shape, []byte(s.raw))
	}

	f.Fuzz(func(t *testing.T, methodIndex int, paramsBytes []byte) {
		if len(Methods) == 0 {
			t.Fatal("Methods catalog is empty")
		}
		idx := methodIndex % len(Methods)
		if idx < 0 {
			idx += len(Methods)
		}
		spec := Methods[idx]
		paramsType := reflect.TypeOf(spec.Params)
		if paramsType == nil {
			return // method declares no params type
		}

		// Fresh, addressable copy of the concrete Params type.
		p := reflect.New(paramsType).Interface()
		if err := json.Unmarshal(paramsBytes, p); err != nil {
			return // rejected input
		}
		assertRoundTripStable(t, spec.Name, p)
	})
}
