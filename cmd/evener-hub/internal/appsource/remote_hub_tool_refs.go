package appsource

import (
	"bytes"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/appwire"
)

// Tool names whose item payloads carry a hub-authored child-session handle.
// A delegate launch result names the child it started; a delegate_send, its
// job_send_message form, or a job_status on a delegate names the same child for
// navigation. The handle is written by agent code with bucketref.RefFor("", childID),
// so it is a remote-local ref that a controller client cannot route without
// translation.
const (
	delegateToolName     = "delegate"
	delegateSendToolName = "delegate_send"
	jobSendMessageTool   = "job_send_message"
	jobStatusToolName    = "job_status"
)

// translateDelegatePayloadRef rewrites the transcript_ref of a hub-authored
// delegate payload from the remote hub's "local:<child>" namespace into the
// controller's "<host>:<child>" namespace. The payload must be a JSON object
// that identifies a delegate: either it carries a delegate_id (a launch, send,
// or status result) or it names itself as type "delegate" (a job_status
// result).
//
// Every other tool payload is opaque model- or tool-authored JSON and stays
// byte-for-byte, as does an opaque "job:<id>" or "proj:<project>:<thread>"
// handle, a payload that does not parse, and a value this source cannot
// represent. A rewritten payload is re-encoded: key order, whitespace and the
// escaping of HTML characters may change, but no field is dropped and text the
// tool runtime appended after the object is kept.
//
// Only the payload's top-level transcript_ref is rewritten. A ref nested in the
// result's own arrays (a delegate_send earlier_results entry, or a job_list row)
// stays in the remote namespace; no controller surface routes by those.
//
// Callers apply this visitor to a delegate_send item's raw state only: that
// tool's output is the delegate's own reply text, which must survive verbatim
// even when it parses as a delegate-shaped report.
func (s *RemoteHubSource) translateDelegatePayloadRef(payload string) string {
	return s.rewriteDelegatePayloadRef(payload, false)
}

// translateCompleteDelegatePayloadRef rewrites only a payload that is exactly
// one JSON object, with no text after it. Older hubs formatted a
// job_send_message reply as the delegate's text ahead of a bracketed footer,
// and such a reply can itself parse as a delegate-shaped report; the footer
// marks it as text, not a receipt.
func (s *RemoteHubSource) translateCompleteDelegatePayloadRef(payload string) string {
	return s.rewriteDelegatePayloadRef(payload, true)
}

func (s *RemoteHubSource) rewriteDelegatePayloadRef(payload string, completeOnly bool) string {
	fields, suffix, ok := decodeLeadingJSONObject(payload)
	if !ok || (completeOnly && suffix != "") || !delegatePayloadIdentity(fields) {
		return payload
	}
	raw, ok := fields["transcript_ref"]
	if !ok {
		return payload
	}
	var ref string
	if err := json.Unmarshal(raw, &ref); err != nil || ref == "" {
		return payload
	}
	translated := s.translateNestedRef(ref)
	if translated == ref {
		return payload
	}
	encoded, err := json.Marshal(translated)
	if err != nil {
		return payload
	}
	fields["transcript_ref"] = encoded
	reencoded, err := json.Marshal(fields)
	if err != nil {
		return payload
	}
	return string(reencoded) + suffix
}

// decodeLeadingJSONObject decodes the JSON object a payload begins with and
// returns the text that follows it. The tool runtime appends plain text to some
// results (a breaker nudge, a truncation footer), so a delegate result is not
// always exactly one object.
func decodeLeadingJSONObject(payload string) (map[string]json.RawMessage, string, bool) {
	decoder := json.NewDecoder(strings.NewReader(payload))
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		return nil, "", false
	}
	return fields, payload[decoder.InputOffset():], true
}

// delegatePayloadIdentity reports whether a payload is one of the hub-authored
// delegate shapes. A launch, send, or status result carries delegate_id (empty
// on a failed start), and a job_status result names its kind explicitly. An
// ordinary tool payload that happens to use either key still needs the tool
// name gate the item translators apply.
func delegatePayloadIdentity(fields map[string]json.RawMessage) bool {
	if _, ok := fields["delegate_id"]; ok {
		return true
	}
	var kind string
	return json.Unmarshal(fields["type"], &kind) == nil && kind == "delegate"
}

// delegatePayloadTool reports whether a tool's output or raw state is one of
// the hub-authored delegate shapes this source translates.
func delegatePayloadTool(toolName string) bool {
	switch toolName {
	case delegateToolName, delegateSendToolName, jobSendMessageTool, jobStatusToolName:
		return true
	default:
		return false
	}
}

// translateDelegateOutputRef translates the output of a delegate-tool item.
// The launch and status outputs are hub-authored JSON receipts, translated
// even when the runtime appended text after them. A legacy job_send_message
// output may be a reply ahead of a footer, so only a complete receipt is
// translated. A delegate_send output is always the delegate's reply text.
func (s *RemoteHubSource) translateDelegateOutputRef(toolName, payload string) string {
	switch toolName {
	case delegateToolName, jobStatusToolName:
		return s.translateDelegatePayloadRef(payload)
	case jobSendMessageTool:
		return s.translateCompleteDelegatePayloadRef(payload)
	default:
		return payload
	}
}

// translateItemDelegateRefs rewrites the child-session handle in a decoded
// transcript item's hub-authored delegate payloads. Items of other tools keep
// their output and raw state untouched.
func (s *RemoteHubSource) translateItemDelegateRefs(item *appwire.ThreadItem) {
	if !delegatePayloadTool(item.ToolName) {
		return
	}
	if item.Output != "" {
		item.Output = s.translateDelegateOutputRef(item.ToolName, item.Output)
	}
	if len(item.Raw) > 0 {
		item.Raw = s.translateRawDelegatePayloadRef(item.Raw)
	}
}

// translateRawItemDelegateRefs is the wire-raw counterpart of
// translateItemDelegateRefs for notifications that carry an item as undecoded
// JSON.
func (s *RemoteHubSource) translateRawItemDelegateRefs(raw json.RawMessage) json.RawMessage {
	fields, ok := rawJSONObject(raw)
	if !ok {
		return raw
	}
	var toolName string
	if err := json.Unmarshal(fields["toolName"], &toolName); err != nil || !delegatePayloadTool(toolName) {
		return raw
	}
	changed := false
	if rawOutput, ok := fields["output"]; ok {
		var output string
		if json.Unmarshal(rawOutput, &output) == nil {
			if translated := s.translateDelegateOutputRef(toolName, output); translated != output {
				fields["output"], _ = json.Marshal(translated)
				changed = true
			}
		}
	}
	if rawState, ok := fields["raw"]; ok {
		if translated := s.translateRawDelegatePayloadRef(rawState); !bytes.Equal(translated, rawState) {
			fields["raw"] = translated
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return encodeRawObject(raw, fields)
}

// translateRawItemCarrier translates one raw notification value that carries a
// transcript item. overlay/upserted nests its ThreadItem in an OverlayItem
// ("item"."item"); the other carriers hand over a bare ThreadItem.
func (s *RemoteHubSource) translateRawItemCarrier(raw json.RawMessage) json.RawMessage {
	fields, ok := rawJSONObject(raw)
	if !ok {
		return raw
	}
	nested, ok := fields["item"]
	if !ok {
		return s.translateRawThreadItem(raw)
	}
	translated := s.translateRawThreadItem(nested)
	if bytes.Equal(translated, nested) {
		return raw
	}
	fields["item"] = translated
	return encodeRawObject(raw, fields)
}

// translateRawItemRefs applies the ref visitors to one raw ThreadItem. Image
// rewriting stays with the callers that own a whole item carrier.
func (s *RemoteHubSource) translateRawItemRefs(raw json.RawMessage) json.RawMessage {
	return s.translateRawItemDelegateRefs(s.translateRawItemActor(raw))
}

// translateRawThreadItem applies every item-level visitor to one raw
// ThreadItem.
func (s *RemoteHubSource) translateRawThreadItem(raw json.RawMessage) json.RawMessage {
	return s.rewriteRawItemImageURLs(s.translateRawItemRefs(raw))
}

// translateRawDelegatePayloadRef decodes, translates, and re-encodes one raw
// JSON state value, falling back to the value it walked when anything fails.
func (s *RemoteHubSource) translateRawDelegatePayloadRef(raw json.RawMessage) json.RawMessage {
	original := string(raw)
	translated := s.translateDelegatePayloadRef(original)
	if translated == original || !json.Valid([]byte(translated)) {
		return raw
	}
	return json.RawMessage(translated)
}
