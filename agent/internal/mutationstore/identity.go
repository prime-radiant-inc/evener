package mutationstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// Request is one client mutation as the store matches it against recorded
// answers. The payload hash is the identity a retry must repeat.
type Request struct {
	Actor            schema.SessionActor
	ClientMutationID string
	Method           string
	Payload          json.RawMessage
	PayloadHash      string
	Preconditions    Preconditions
}

// NewRequest builds the canonical request the store journals and validates.
func NewRequest(method, id string, payload any) (Request, error) {
	if method == "" {
		return Request{}, errors.New("client mutation method is required")
	}
	if id == "" {
		return Request{}, errors.New("client mutation ID is required")
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		return Request{}, fmt.Errorf("marshal client mutation payload: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return Request{
		Actor:            schema.SessionActor{Kind: "human"},
		ClientMutationID: id,
		Method:           method,
		Payload:          canonical,
		PayloadHash:      hex.EncodeToString(sum[:]),
	}, nil
}

func validateClientMutationRequest(request Request) error {
	if request.ClientMutationID == "" {
		return errors.New("client mutation ID is required")
	}
	if request.Method == "" {
		return errors.New("client mutation method is required")
	}
	if len(request.Payload) == 0 || !json.Valid(request.Payload) {
		return errors.New("client mutation payload must be valid JSON")
	}
	sum := sha256.Sum256(request.Payload)
	if request.PayloadHash != hex.EncodeToString(sum[:]) {
		return errors.New("client mutation payload hash does not match payload")
	}
	return nil
}

// answers reports whether request is the one this record was made for. A
// turn/cancelQueued that names its message by entry id is the same request
// wherever its client saw that message stand.
func (r Record) answers(request Request) bool {
	if r.Method != request.Method {
		return false
	}
	if r.PayloadHash == request.PayloadHash {
		return true
	}
	switch r.Method {
	case MethodCancel:
		entryID := request.Preconditions.ExpectedEntryID
		return entryID != "" && r.Preconditions.ExpectedEntryID == entryID
	case MethodSessionMessage:
		if peerMessagePayloadsMatch(r.ClientMutationID, r.Payload, request.Payload) {
			return true
		}
		hash, ok := canonicalPeerMessagePayloadHash(request.ClientMutationID, request.Payload)
		return len(r.Payload) == 0 && ok && r.PayloadHash == hash
	default:
		return false
	}
}

// AskResolution returns nil for an unfenced record. Named calls are a union,
// while unnamed restored populations are nested, so their count takes MAX.
func (p Preconditions) AskResolution() *schema.AskResolution {
	if len(p.AskCaptures) == 0 {
		return nil
	}
	out := &schema.AskResolution{Calls: []appwire.PendingAskCall{}}
	seen := make(map[appwire.PendingAskCall]bool)
	for _, capture := range p.AskCaptures {
		out.LegacyCount = max(out.LegacyCount, capture.Resolution.LegacyCount)
		for _, call := range capture.Resolution.Calls {
			if !seen[call] {
				seen[call] = true
				out.Calls = append(out.Calls, call)
			}
		}
	}
	return out
}

// peerMessagePayloadsMatch reports whether two recorded peer-message payloads
// for id represent the same send across a remote sender's source-prefix change
// (<hub-id>:<thread> versus <host-name>:<thread>).
func peerMessagePayloadsMatch(id string, leftRaw, rightRaw json.RawMessage) bool {
	left, ok := canonicalizePeerMessagePayload(id, leftRaw)
	if !ok {
		return false
	}
	right, ok := canonicalizePeerMessagePayload(id, rightRaw)
	return ok && bytes.Equal(left, right)
}

func canonicalPeerMessagePayloadHash(id string, raw json.RawMessage) (string, bool) {
	out, ok := canonicalizePeerMessagePayload(id, raw)
	if !ok {
		return "", false
	}
	sum := sha256.Sum256(out)
	return hex.EncodeToString(sum[:]), true
}

// SettlePeerMessagePayloadHash stores the canonical retry hash on a peer-message
// record before its payload is dropped, so a later retry still matches it.
func SettlePeerMessagePayloadHash(record *Record) {
	if record.Method != MethodSessionMessage || len(record.Payload) == 0 {
		return
	}
	if hash, ok := canonicalPeerMessagePayloadHash(record.ClientMutationID, record.Payload); ok {
		record.PayloadHash = hash
	}
}

func canonicalizePeerMessagePayload(id string, raw json.RawMessage) ([]byte, bool) {
	var p PeerMessagePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, false
	}
	p.FromRef = canonicalPeerSenderRef(p.FromRef)
	p.Provenance = canonicalPeerProvenance(id, p.Provenance)
	out, err := json.Marshal(p)
	return out, err == nil
}

func canonicalPeerSenderRef(raw string) string {
	ref, err := appwire.ParseRef(raw)
	if err != nil || ref.SourceID == appwire.LocalSourceID {
		return raw
	}
	return "remote:" + ref.ThreadID
}

func canonicalPeerProvenance(id string, p *provenance.Causal) *provenance.Causal {
	cloned := provenance.Clone(p)
	if cloned == nil {
		return nil
	}
	for i := range cloned.Chain {
		if cloned.Chain[i].Kind == provenance.EntryKindSessionMessage && cloned.Chain[i].DeliveryID == id {
			cloned.Chain[i].SessionID = canonicalPeerSenderRef(cloned.Chain[i].SessionID)
		}
	}
	return cloned
}
