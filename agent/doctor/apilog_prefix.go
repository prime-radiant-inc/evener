package doctor

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"time"

	"primeradiant.com/evener/llm/apilog"
)

// Cache-miss attribution causes stamped on APICallRow.CacheMissCause.
const (
	CacheMissFirstRequest  = "first_request"
	CacheMissModelChanged  = "model_changed"
	CacheMissPrefixChanged = "prefix_changed"
	CacheMissIdleGap       = "idle_gap"
	CacheMissUnexplained   = "unexplained"

	cacheMissMinUncachedTokens = 1024
	cacheMissIdleGapMs         = int64(5 * time.Minute / time.Millisecond)
)

type cacheMissPredecessor struct {
	timestamp time.Time
	model     string
	body      apilog.EncodedBody
}

type cacheMissTracker map[string]cacheMissPredecessor

func (t cacheMissTracker) observe(record apilog.APIAttemptRecord, row *APICallRow, threshold int, matched bool) {
	model := cmp.Or(record.RequestModel, record.Request.Model)
	prev, hasPrev := t[record.ProviderInstance]
	t[record.ProviderInstance] = cacheMissPredecessor{timestamp: record.Timestamp, model: model, body: record.Request.Body}
	if !matched || row.UncachedInput == nil || *row.UncachedInput < cacheMissMinUncachedTokens ||
		(row.CacheRead != nil && *row.CacheRead > 0 && *row.UncachedInput < threshold) {
		return
	}
	if !hasPrev {
		row.CacheMissCause = CacheMissFirstRequest
		return
	}
	bothTS := !record.Timestamp.IsZero() && !prev.timestamp.IsZero()
	if bothTS && !record.Timestamp.Before(prev.timestamp) {
		row.GapMs = new(record.Timestamp.Sub(prev.timestamp).Milliseconds())
	}
	if prev.model != "" && model != "" && model != prev.model {
		row.CacheMissCause = CacheMissModelChanged
		return
	}
	if bothTS && row.GapMs == nil {
		row.CacheMissCause = CacheMissUnexplained
		return
	}
	prevHash, prevOK := extractStaticPrefixHash(prev.body)
	curHash, curOK := extractStaticPrefixHash(record.Request.Body)
	if prevOK && curOK && curHash != prevHash {
		row.CacheMissCause = CacheMissPrefixChanged
		return
	}
	if prevOK && curOK && row.GapMs != nil && *row.GapMs >= cacheMissIdleGapMs {
		row.CacheMissCause = CacheMissIdleGap
		return
	}
	row.CacheMissCause = CacheMissUnexplained
}

func extractStaticPrefixHash(encoded apilog.EncodedBody) ([32]byte, bool) {
	if !encoded.Exact || encoded.CredentialValuesExcluded {
		return [32]byte{}, false
	}
	raw, err := apilog.DecodeBody(encoded)
	if err != nil {
		return [32]byte{}, false
	}
	if raw = bytes.TrimSpace(raw); len(raw) == 0 || raw[0] != '{' {
		return [32]byte{}, false
	}
	var env struct {
		System            json.RawMessage   `json:"system"`
		Instructions      json.RawMessage   `json:"instructions"`
		SystemInstruction json.RawMessage   `json:"system_instruction"`
		Tools             json.RawMessage   `json:"tools"`
		Messages          []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return [32]byte{}, false
	}
	h := sha256.New()
	var buf bytes.Buffer
	writeCompactHash(h, &buf, "system", env.System)
	writeCompactHash(h, &buf, "instructions", env.Instructions)
	writeCompactHash(h, &buf, "system_instruction", env.SystemInstruction)
	writeCompactHash(h, &buf, "tools", env.Tools)
	for _, msg := range env.Messages {
		var meta struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(msg, &meta); err != nil || (meta.Role != "system" && meta.Role != "developer") {
			break
		}
		writeCompactHash(h, &buf, "msg", msg)
	}
	return [32]byte(h.Sum(nil)), true
}

func writeCompactHash(h hash.Hash, buf *bytes.Buffer, tag string, raw json.RawMessage) {
	buf.Reset()
	if len(raw) == 0 || json.Compact(buf, raw) != nil {
		return
	}
	h.Write(fmt.Appendf(nil, "%s:%d:", tag, buf.Len()))
	h.Write(buf.Bytes())
}
