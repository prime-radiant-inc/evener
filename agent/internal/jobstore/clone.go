package jobstore

import "primeradiant.com/evener/agent/provenance"

// clonePtr copies the pointee. Only for types whose fields are all values.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// cloneSlice copies a slice, preserving the nil/empty distinction so a clone
// stays byte-identical to the same payload decoded fresh from the log.
func cloneSlice[T any](in []T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	copy(out, in)
	return out
}

// cloneJSONValue deep-copies a value decoded by encoding/json into an any: the
// containers (object, array) are rebuilt and the scalars (string, float64,
// bool, nil) are immutable values that copy by assignment. Folded payloads
// come only from json.Unmarshal, so no other shape reaches here.
func cloneJSONValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = cloneJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = cloneJSONValue(val)
		}
		return out
	default:
		return v
	}
}

// cloneCausal deep-copies causal provenance verbatim. provenance.Clone is not
// usable here: it also truncates the chain and nils an empty value, so it would
// not reproduce what the log holds.
func cloneCausal(p *provenance.Causal) *provenance.Causal {
	if p == nil {
		return nil
	}
	out := *p
	out.WatchKeys = cloneSlice(p.WatchKeys)
	out.Chain = cloneSlice(p.Chain)
	out.FireKeys = cloneSlice(p.FireKeys)
	return &out
}

func cloneWatchSend(ws *WatchSendState) *WatchSendState {
	if ws == nil {
		return nil
	}
	out := *ws
	out.Provenance = cloneCausal(ws.Provenance)
	return &out
}

// Clone returns a copy of r that shares no mutable state with it; nil clones to
// nil. The store and the agent's job manager hand records across lock
// boundaries through it.
func (r *JobRecord) Clone() *JobRecord {
	if r == nil {
		return nil
	}
	c := *r
	c.LastActivity = clonePtr(r.LastActivity)
	c.EndedAt = clonePtr(r.EndedAt)
	c.ExitCode = clonePtr(r.ExitCode)
	c.ProcessStartTime = clonePtr(r.ProcessStartTime)
	c.StructuredResult = cloneJSONValue(r.StructuredResult)
	c.StructuredResultValid = clonePtr(r.StructuredResultValid)
	c.Provenance = cloneCausal(r.Provenance)
	c.NotificationProvenance = cloneCausal(r.NotificationProvenance)
	return &c
}
