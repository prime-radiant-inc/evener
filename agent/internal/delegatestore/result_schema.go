package delegatestore

import (
	"encoding/json"
	"fmt"
)

// RestoreResultSchema decodes the descriptor's committed result schema. A nil
// or empty schema restores as nil, and each call returns an independent map.
func (d Descriptor) RestoreResultSchema() (map[string]any, error) {
	if len(d.ResultSchema) == 0 {
		return nil, nil
	}
	var resultSchema map[string]any
	if err := json.Unmarshal(d.ResultSchema, &resultSchema); err != nil {
		return nil, fmt.Errorf("decode committed delegate result schema: %w", err)
	}
	return resultSchema, nil
}
