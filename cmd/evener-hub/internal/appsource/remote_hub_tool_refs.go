package appsource

import (
	"encoding/json"

	"primeradiant.com/evener/appwire"
)

// Tool names whose item payloads carry a hub-authored child-session handle.
// A delegate launch result names the child it started; a delegate_send or a
// job_status on a delegate names the same child for navigation. The handle is
// written by agent code with encodeRef("", childID), so it is a remote-local
// ref that a controller client cannot route without translation.
const (
	delegateToolName     = "delegate"
	delegateSendToolName = "delegate_send"
	jobSendMessageTool   = "job_send_message"
	jobStatusToolName    = "job_status"
)

// translateDelegatePayloadRef rewrites the transcript_ref of a hub-authored
// delegate payload from the remote hub's "local:<child>" namespace into the
// controller's "<host>:<child>" namespace. The payload must be a JSON object
// that identifies a delegate: either it carries a delegate_id (a launch or
// send result) or it names itself as type "delegate" (a job_status result).
//
// Every other tool payload is opaque model- or tool-authored JSON and stays
// byte-for-byte, as does an opaque "job:<id>" or "proj:<project>:<thread>"
// handle, a payload that does not parse, and a value this source cannot
// represent. A rewritten payload is re-encoded: key order and whitespace may
// change, but no field is dropped.
func (s *RemoteHubSource) translateDelegatePayloadRef(payload string) string {
	fields, ok := rawJSONObject([]byte(payload))
	if !ok {
		return payload
	}
	if !delegatePayloadIdentity(fields) {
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
	translated, err := s.fromRemoteRefString(ref)
	if err != nil || translated == ref {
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
	return string(reencoded)
}

// delegatePayloadIdentity reports whether a payload is one of the hub-authored
// delegate shapes. A launch result always carries delegate_id (empty on a
// failed start), and a job_status result names its kind explicitly. An
// ordinary tool payload that happens to use either key still needs the tool
// name gate the item translators apply.
func delegatePayloadIdentity(fields map[string]json.RawMessage) bool {
	if _, ok := fields["delegate_id"]; ok {
		return true
	}
	var kind string
	return json.Unmarshal(fields["type"], &kind) == nil && kind == "delegate"
}

// translateItemDelegateRefs rewrites the child-session handle in a decoded
// transcript item's hub-authored delegate payloads. Items of other tools keep
// their output and raw state untouched.
func (s *RemoteHubSource) translateItemDelegateRefs(item *appwire.ThreadItem) {
	if item.Output != "" && item.ToolName == delegateToolName {
		item.Output = s.translateDelegatePayloadRef(item.Output)
	}
	if len(item.Raw) > 0 && rawDelegatePayloadTool(item.ToolName) {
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
	if err := json.Unmarshal(fields["toolName"], &toolName); err != nil {
		return raw
	}
	changed := false
	if rawOutput, ok := fields["output"]; ok && toolName == delegateToolName {
		var output string
		if json.Unmarshal(rawOutput, &output) == nil {
			if translated := s.translateDelegatePayloadRef(output); translated != output {
				fields["output"], _ = json.Marshal(translated)
				changed = true
			}
		}
	}
	if rawState, ok := fields["raw"]; ok && rawDelegatePayloadTool(toolName) {
		if translated := s.translateRawDelegatePayloadRef(rawState); string(translated) != string(rawState) {
			fields["raw"] = translated
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return encodeRawObject(raw, fields)
}

// rawDelegatePayloadTool reports whether a tool's raw state is one of the
// hub-authored delegate shapes this source translates.
func rawDelegatePayloadTool(toolName string) bool {
	switch toolName {
	case delegateSendToolName, jobSendMessageTool, jobStatusToolName:
		return true
	default:
		return false
	}
}

// translateRawDelegatePayloadRef decodes, translates, and re-encodes one raw
// JSON state value, falling back to the value it walked when anything fails.
func (s *RemoteHubSource) translateRawDelegatePayloadRef(raw json.RawMessage) json.RawMessage {
	translated := s.translateDelegatePayloadRef(string(raw))
	if translated == string(raw) {
		return raw
	}
	var decoded json.RawMessage
	if err := json.Unmarshal([]byte(translated), &decoded); err != nil {
		return raw
	}
	return decoded
}
