package toolexec

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// MarshalBoundedJSON encodes v as compact JSON and refuses a result whose
// character count exceeds maxChars. A non-positive maxChars leaves the result
// unbounded.
func MarshalBoundedJSON(v any, maxChars int) (string, error) {
	encoded, fit, err := MarshalBoundedJSONWithFit(v, maxChars)
	if err != nil {
		return "", err
	}
	if !fit {
		return "", fmt.Errorf("job tool JSON output exceeds %d characters after bounding", maxChars)
	}
	return encoded, nil
}

// MarshalBoundedJSONWithFit encodes v as compact JSON and reports whether its
// character count fits maxChars. A non-positive maxChars is unbounded. A
// non-fitting result returns ("", false, nil); a marshaling failure returns the
// encoder error.
func MarshalBoundedJSONWithFit(v any, maxChars int) (string, bool, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return "", false, err
	}
	if maxChars <= 0 || utf8.RuneCount(encoded) <= maxChars {
		return string(encoded), true, nil
	}
	return "", false, nil
}
