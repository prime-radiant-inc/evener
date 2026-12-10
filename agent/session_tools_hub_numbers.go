package agent

import (
	"bytes"
	"encoding/json"
	"maps"
	"strconv"

	"primeradiant.com/evener/appwire"
)

// Selected numeric tokens must satisfy the wire integer decoder before schema
// validation. Ordinary fields and repairable strings retain their existing path.
func managerQuestionPrevalidator(previous func(map[string]any) error) func(map[string]any) error {
	return func(args map[string]any) error {
		if previous != nil {
			if err := previous(args); err != nil {
				return err
			}
		}
		hub, _ := args["hub"].(map[string]any)
		for _, fields := range []map[string]any{args, hub} {
			if number, ok := fields["expected_ask_revision"].(json.Number); ok {
				var revision uint64
				if err := json.Unmarshal([]byte(number), &revision); err != nil {
					return appwire.InvalidParams(err.Error())
				}
			}
		}
		for _, key := range []string{"offset", "limit"} {
			if number, ok := hub[key].(json.Number); ok {
				var bound int
				if err := json.Unmarshal([]byte(number), &bound); err != nil {
					return appwire.InvalidParams(err.Error())
				}
			}
		}
		return nil
	}
}

// Only the fence revision and pending-page bounds bypass float64. All ordinary
// arguments retain the default decoder's values, types and JSON error handling.
func unmarshalManagerQuestionArguments(raw []byte, args *map[string]any) error {
	// The raw-field pass is the gate: an ordinary call (no fence, no page)
	// goes straight to encoding/json's default decode, exactly as before.
	var fields, hubFields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return json.Unmarshal(raw, args)
	}
	_ = json.Unmarshal(fields["hub"], &hubFields)
	_, fenced := fields["expected_ask_revision"]
	page := false
	for key := range hubFields {
		if managerQuestionHubNumber(key) {
			page = true
			break
		}
	}
	if !fenced && !page {
		return json.Unmarshal(raw, args)
	}
	// Selected values must not visit float64, even when they exceed its range.
	// One number-preserving decode feeds both the selected tokens and the
	// ordinary view; converting the ordinary numbers is what reproduces the
	// default decoder's values and types.
	var exact map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&exact); err != nil {
		return json.Unmarshal(raw, args)
	}
	hub, _ := exact["hub"].(map[string]any)
	for key, value := range exact {
		if key == "expected_ask_revision" && fenced {
			continue
		}
		if key == "hub" && hub != nil {
			for hubKey, hubValue := range hub {
				if managerQuestionHubNumber(hubKey) {
					continue
				}
				converted, ok := ordinaryJSONNumbers(hubValue)
				if !ok {
					return json.Unmarshal(raw, args)
				}
				hub[hubKey] = converted
			}
			continue
		}
		converted, ok := ordinaryJSONNumbers(value)
		if !ok {
			// Keep the untouched input's diagnostic offsets and partial
			// argument view when an ordinary number fails default decoding.
			return json.Unmarshal(raw, args)
		}
		exact[key] = converted
	}
	if *args == nil {
		*args = exact
	} else {
		maps.Copy(*args, exact)
	}
	return nil
}

// managerQuestionHubNumber reports whether hubKey is a hub field whose numeric
// token must reach the handler without visiting float64: job_status's
// pending-page bounds and the fence revision.
func managerQuestionHubNumber(hubKey string) bool {
	switch hubKey {
	case "expected_ask_revision", "offset", "limit":
		return true
	}
	return false
}

// ordinaryJSONNumbers converts the values a number-preserving decode produced
// into the shapes encoding/json's default interface decode would have produced.
// A number outside float64's range fails: the caller replays the default decode
// so encoding/json supplies the exact error and its partial argument view.
func ordinaryJSONNumbers(value any) (any, bool) {
	switch v := value.(type) {
	case json.Number:
		number, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return nil, false
		}
		return number, true
	case map[string]any:
		for key, item := range v {
			converted, ok := ordinaryJSONNumbers(item)
			if !ok {
				return nil, false
			}
			v[key] = converted
		}
		return v, true
	case []any:
		for i, item := range v {
			converted, ok := ordinaryJSONNumbers(item)
			if !ok {
				return nil, false
			}
			v[i] = converted
		}
		return v, true
	default:
		return value, true
	}
}
