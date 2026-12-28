package appsource

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"primeradiant.com/evener/appwire"
)

// remoteHubNamespace is the source ID a remote hub always uses for its own
// local sessions (cmd/evener-hub builds ServerConfig{SourceID: "local"} and
// registers NewLocalDaemonSourceWithEntries("local", ...)). A remote hub's refs
// are therefore always "local:<thread>". Any other source ID in a remote
// response cannot be represented in the controller's source namespace without
// collision (appwire/refs.go splits on the first colon only), so it is refused
// rather than passed through.
const remoteHubNamespace = "local"

// toRemoteRef translates a controller-side address into the remote hub's
// namespace. An empty rawRef keeps the bare threadID (which may itself be
// empty) and defaults the source to "local". A non-empty rawRef must name this
// source; any other source is refused with "source not found: <id>" rather than
// silently retargeted, mirroring LocalDaemonSource.localEntryForRefMode.
//
// Only the ref may be forwarded from the result, never its ThreadID as the
// request's threadId. A ref outlives the session instance behind it, so after a
// Clear its suffix names the replaced one, and the remote hub's reads prefer a
// threadId to the ref. A request forwards the caller's own threadId, empty
// included.
func (s *RemoteHubSource) toRemoteRef(rawRef, threadID string) (appwire.Ref, error) {
	rawRef = strings.TrimSpace(rawRef)
	if rawRef == "" {
		return appwire.Ref{SourceID: remoteHubNamespace, ThreadID: threadID}, nil
	}
	ref, err := appwire.ParseRef(rawRef)
	if err != nil {
		return appwire.Ref{}, err
	}
	if ref.SourceID != s.id {
		return appwire.Ref{}, fmt.Errorf("%w: %s", ErrSourceNotFound, ref.SourceID)
	}
	return appwire.Ref{SourceID: remoteHubNamespace, ThreadID: ref.ThreadID}, nil
}

// remapRemoteSourceIDs rewrites a thread/list SourceIDs filter from controller
// host names into the remote hub's namespace. Only this source's own ID is
// representable remotely ("local"); every other entry is dropped.
//
// An empty controller filter means "every source the controller has", NOT
// "whatever sources the remote hub has": this source must still ask the remote
// for its own "local" source alone. Left unfiltered, the remote would also
// return threads from ITS OWN nested remote sources, whose refs live in another
// hub's namespace and cannot be represented here. fromRemoteThread refuses such
// a ref and translateOut drops that unaddressable row, so an unfiltered forward
// would quietly omit threads the controller can never route to; asking only for
// "local" keeps the response to the threads this source can represent.
// sourceAllowedForList gates whether this source is called at all; within the
// call the answer is always exactly "local".
func remapRemoteSourceIDs(sourceID string, ids []string) []string {
	if len(ids) == 0 {
		return []string{remoteHubNamespace}
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == sourceID {
			out = append(out, remoteHubNamespace)
		}
	}
	return out
}

// fromRemoteRefString maps a remote "local:<thread>" ref back into the
// controller's "<host>:<thread>" namespace. An empty ref stays empty. A ref
// whose source is not "local" is a nested remote hub the controller cannot
// address; it is refused with a typed InternalError.
func (s *RemoteHubSource) fromRemoteRefString(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	ref, err := appwire.ParseRef(raw)
	if err != nil {
		return "", err
	}
	if ref.SourceID != remoteHubNamespace {
		return "", appwire.InternalError(fmt.Sprintf(
			"remote hub source %s: remote ref %q uses unsupported source %q; only %q is representable",
			s.id, raw, ref.SourceID, remoteHubNamespace))
	}
	return appwire.Ref{SourceID: s.id, ThreadID: ref.ThreadID}.String(), nil
}

// fromRemoteThreadStartError rewrites evidence carried by a failed creation.
// Successful response translation cannot see it: the router discards the
// result when the owner's handler fails.
func (s *RemoteHubSource) fromRemoteThreadStartError(err error) error {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return err
	}
	encoded, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		return err
	}
	var partial appwire.ThreadStartPartialErrorData
	if json.Unmarshal(encoded, &partial) != nil || partial.CreatedRef == "" {
		return err
	}
	ref, translateErr := s.fromRemoteRefString(partial.CreatedRef)
	if translateErr != nil {
		// An unaddressable remote ref cannot name a controller-owned session.
		// Preserve the refusal, but never leak a remote-local address.
		return wire.WithThreadStartPartial("", "")
	}
	return wire.WithThreadStartPartial(ref, partial.CreatedInstanceID)
}

// forwardedRemoteThreadCapabilities is the controller-side half of a remote
// thread's capability answer: the actions this source can forward to a host
// whose initialize handshake advertises features. maskRemoteThreadCapabilities
// intersects it with the remote daemon's own claim, so a client sees an action
// only when both the remote session supports it and this controller can carry
// it.
//
// Attachment owns protocol compatibility: an installed channel passes the
// attach handshake's exact AppWire version check, so the peer routes every v7
// mutation this source implements in remote_hub_mutations.go. The FeatureSet
// still narrows the five actions it names. A hub that disclaims TurnStart,
// TurnSteer, ThreadClear, ThreadShutdown or ForkFromTurn stays masked even when
// its daemon claims the action.
//
// The remaining actions have no hub-level feature bit. They ride the remote
// daemon's own claim: a daemon that advertises the action comes from a build
// that serves its route, and this source's forwarder is the other half of the
// intersection.
//
// PageBefore stays off: the controller cannot yet join a remote page to its
// paging window (#3176). VoicePresentationContextV1 stays off too: turn forwarding
// reaches the peer's public hub input, which cannot accept this controller's
// journal-backed voice transport identity. Every field starts masked, so a
// capability added to appwire.ThreadCapabilities later stays invisible until
// this policy names the method that answers for it.
func forwardedRemoteThreadCapabilities(features appwire.FeatureSet) appwire.ThreadCapabilities {
	return appwire.ThreadCapabilities{
		Send:              features.TurnStart,
		Steer:             features.TurnSteer,
		Interrupt:         true,
		Compact:           true,
		Clear:             features.ThreadClear,
		ForkFromTurn:      features.ForkFromTurn,
		Shutdown:          features.ThreadShutdown,
		ChangeModel:       true,
		ChangeVisionModel: true,
		Queue:             true,
		Goal:              true,
		SharedNotes:       true,
		Rename:            true,
		SkillInput:        true,
		CommandInput:      true,
		FileInput:         features.FileInput,
		AskFence:          true,
		StopSubagent:      true,
		WindowRead:        true,
	}
}

// forwardedThreadCapabilitiesFor returns the forwarded set for client, from the
// features its own initialize response supplied. A nil client is the
// notification translator's test-only shape and fails closed.
func (s *RemoteHubSource) forwardedThreadCapabilitiesFor(client *appwire.Client) appwire.ThreadCapabilities {
	if client == nil {
		return appwire.ThreadCapabilities{}
	}
	return forwardedRemoteThreadCapabilities(client.Features())
}

// maskRemoteThreadCapabilities intersects the capability set a remote hub reported
// for its own thread with the actions this source can carry for that host.
//
// The remote hub reports the capabilities of its OWN session daemon: they describe
// what the remote daemon can do, not what this controller can forward. Forwarding
// the remote's set verbatim would advertise an action this controller cannot carry:
// it would fail with an internal error the moment a client used one (the hub gates
// each of them on exactly these fields — cmd/evener-hub's threadActionAvailable).
// forwarded is forwardedRemoteThreadCapabilities over the host's handshake
// feature set.
//
// Fields are listed one by one rather than copied wholesale so a capability added
// to appwire.ThreadCapabilities later starts masked until a component names the
// method that answers for it.
func maskRemoteThreadCapabilities(remote, forwarded appwire.ThreadCapabilities) appwire.ThreadCapabilities {
	return appwire.ThreadCapabilities{
		Send:              remote.Send && forwarded.Send,
		Steer:             remote.Steer && forwarded.Steer,
		Interrupt:         remote.Interrupt && forwarded.Interrupt,
		Compact:           remote.Compact && forwarded.Compact,
		Clear:             remote.Clear && forwarded.Clear,
		ForkFromTurn:      remote.ForkFromTurn && forwarded.ForkFromTurn,
		Shutdown:          remote.Shutdown && forwarded.Shutdown,
		ChangeModel:       remote.ChangeModel && forwarded.ChangeModel,
		ChangeVisionModel: remote.ChangeVisionModel && forwarded.ChangeVisionModel,
		Queue:             remote.Queue && forwarded.Queue,
		Goal:              remote.Goal && forwarded.Goal,
		SharedNotes:       remote.SharedNotes && forwarded.SharedNotes,
		Rename:            remote.Rename && forwarded.Rename,
		SkillInput:        remote.SkillInput && forwarded.SkillInput,
		CommandInput:      remote.CommandInput && forwarded.CommandInput,
		FileInput:         remote.FileInput && forwarded.FileInput,
		AskFence:          remote.AskFence && forwarded.AskFence,
		StopSubagent:      remote.StopSubagent && forwarded.StopSubagent,
		WindowRead:        remote.WindowRead && forwarded.WindowRead,
	}
}

// capabilitiesField is the JSON field name of every capability set a remote
// response or notification can carry. appwire has exactly two shapes, and
// translateThreadRaw plus the status-frame branch of translateNotification cover
// both:
//
//   - EvenerThread.Capabilities (appwire/types_thread.go), nested as
//     "capabilities" inside the "evener" object of every Thread — the snapshot's
//     thread and the one a thread/started notification carries.
//   - ThreadStatusChangedParams.Capabilities, the top-level "capabilities" of
//     the one notification whose params carry a set of their own
//     (thread/status/changed).
//
// Enumerating them like this is the point: a capability added to another payload
// later has to be named here, and until then it is not masked.
const capabilitiesField = "capabilities"

// maskRemoteCapabilitiesRaw applies maskRemoteThreadCapabilities to a raw JSON
// capabilities object in a payload this source is translating. A value it cannot
// decode is returned byte-for-byte: the mask narrows the actions a client can
// reach, and must never drop or re-mint a field a newer remote hub sent.
func maskRemoteCapabilitiesRaw(raw json.RawMessage, forwarded appwire.ThreadCapabilities) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var remote appwire.ThreadCapabilities
	if err := json.Unmarshal(raw, &remote); err != nil {
		return raw
	}
	masked, err := json.Marshal(maskRemoteThreadCapabilities(remote, forwarded))
	if err != nil {
		return raw
	}
	return masked
}

// nestedSessionRefFields are the JSON field names whose values carry a session
// handle nested inside a larger payload: thread diagnostics
// (jobs[].transcriptRef, delegates[].transcriptRef), the job and delegate
// projections those arrays hold, and job-activity rows (ownerRef/childRef). A
// value that is the remote hub's own "local:<thread>" handle is translated into
// the controller namespace; every other value is left exactly as it arrived, so
// the opaque "job:<id>" and "proj:<project>:<thread>" handles keep working and a
// nested hub's ref is not silently rewritten. The top-level routing "ref" and
// "parentRef" fields are deliberately NOT in this set: routing depends on them,
// so an unrepresentable one must be refused rather than passed through (see
// translateNotification and translateThreadRaw).
var nestedSessionRefFields = map[string]struct{}{
	"transcriptRef": {},
	"childRef":      {},
	"ownerRef":      {},
	"sessionRef":    {},
}

// pendingEscalationsField is the EvenerThread field holding the redacted
// approval cards for the sandbox escalations currently blocked on a session.
// Each entry's "ref" is a session handle a client routes the card by (see
// appwire.SandboxEscalationRequested), so it moves into the controller
// namespace with the rest of the thread. It is translated structurally in
// translateThreadRaw rather than by adding "ref" to nestedSessionRefFields:
// "ref" is the routing key at every structural location it appears in, and that
// shared set is only for field names that always hold a session handle.
const pendingEscalationsField = "pendingEscalations"

// translatePendingEscalationsRaw rewrites the "ref" of every entry in a
// pendingEscalations JSON array into the controller namespace, preserving every
// other field. It never fails: a value it cannot decode is returned byte-for-
// byte, mirroring translateNestedRefs, and an unrepresentable ref (a nested
// hub's, an opaque handle) is left exactly as it arrived.
func (s *RemoteHubSource) translatePendingEscalationsRaw(raw json.RawMessage) json.RawMessage {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return raw
	}
	for index := range entries {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entries[index], &fields); err != nil || fields == nil {
			continue
		}
		handle, ok := fields["ref"]
		if !ok {
			continue
		}
		var rawRef string
		if err := json.Unmarshal(handle, &rawRef); err != nil {
			continue
		}
		encoded, err := json.Marshal(s.translateNestedRef(rawRef))
		if err != nil {
			continue
		}
		fields["ref"] = encoded
		entry, err := json.Marshal(fields)
		if err != nil {
			continue
		}
		entries[index] = entry
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return raw
	}
	return encoded
}

// opaquePayloadFields are JSON fields whose values are arbitrary model or tool
// JSON, not the hub's own structures: a turn's items ("turns", and the "raw"
// item payload), a delegate's result packet ("message"/"structuredResult").
// Their contents share this doc's field names by coincidence — a tool argument
// named transcriptRef is a tool argument — so the nested-ref walk must not
// descend into them.
//
// The hub-authored exception is a delegate item payload, which the nested walk
// skips on purpose and translateItemDelegateRefs handles instead: a delegate
// launch result's output, and the output or raw state of a delegate_send,
// job_send_message, or job_status, carries its own transcript_ref (see
// remote_hub_tool_refs.go).
var opaquePayloadFields = map[string]struct{}{
	"turns":            {},
	"raw":              {},
	"message":          {},
	"structuredResult": {},
}

// translateNestedRef maps a nested session handle into the controller
// namespace. A value that is not the remote hub's own "local:<thread>" handle is
// returned unchanged: "job:<id>" and "proj:<project>:<thread>" are opaque to
// this translation, and a nested hub's ref is not addressable here.
func (s *RemoteHubSource) translateNestedRef(handle string) string {
	if handle == "" {
		return handle
	}
	translated, err := s.fromRemoteRefString(handle)
	if err != nil {
		return handle
	}
	return translated
}

// translateNestedRefs walks a raw JSON value and translates every nested session
// handle it finds, preserving every leaf it does not recognize. It never fails:
// a value it cannot decode is returned byte-for-byte, so a notification can
// never be dropped by this pass. OpaquePayloadFields subtrees are skipped
// entirely; see their comment.
func (s *RemoteHubSource) translateNestedRefs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw
	}
	switch trimmed[0] {
	case '{':
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
			return raw
		}
		for key, value := range fields {
			if _, opaque := opaquePayloadFields[key]; opaque {
				continue
			}
			if _, ok := nestedSessionRefFields[key]; ok {
				var handle string
				if err := json.Unmarshal(value, &handle); err != nil {
					continue
				}
				encoded, err := json.Marshal(s.translateNestedRef(handle))
				if err != nil {
					continue
				}
				fields[key] = encoded
				continue
			}
			fields[key] = s.translateNestedRefs(value)
		}
		encoded, err := json.Marshal(fields)
		if err != nil {
			return raw
		}
		return encoded
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return raw
		}
		for index := range items {
			items[index] = s.translateNestedRefs(items[index])
		}
		encoded, err := json.Marshal(items)
		if err != nil {
			return raw
		}
		return encoded
	default:
		return raw
	}
}

// fromRemoteThread rewrites every ref-bearing field of a thread the remote hub
// returned. Thread.Source becomes this source's ID; Evener.Ref and
// Evener.ParentRef (sub-thread aliases) and each
// Evener.PendingEscalations[].Ref move from "local:" to "<host>:".
// Evener.InstanceID is deliberately left byte-for-byte untouched: it is an
// opaque precondition token round-tripped into turn/start.expectedInstanceId.
// Evener.Capabilities is masked to the actions this source can forward: the
// remote hub describes its own daemon, not this controller's ability to reach it.
// Nested session handles inside Evener.Diagnostics (a job's or delegate's
// transcriptRef) and Evener.PendingEscalations (each entry's ref, which clients
// route an escalation card by) are translated too; see translateNestedRef. A
// delegate item payload's own transcript_ref is opaque to the JSON walk and is
// translated by translateItemDelegateRefs on both the typed and raw item
// paths.
func (s *RemoteHubSource) fromRemoteThread(thread appwire.Thread, forwarded appwire.ThreadCapabilities) (appwire.Thread, error) {
	thread.Source = s.id
	thread.Evener.Capabilities = maskRemoteThreadCapabilities(thread.Evener.Capabilities, forwarded)
	ref, err := s.fromRemoteRefString(thread.Evener.Ref)
	if err != nil {
		return appwire.Thread{}, err
	}
	thread.Evener.Ref = ref
	if thread.Evener.ParentRef != "" {
		parent, err := s.fromRemoteRefString(thread.Evener.ParentRef)
		if err != nil {
			return appwire.Thread{}, err
		}
		thread.Evener.ParentRef = parent
	}
	// The remote daemon stamps each pending escalation card with the owning
	// session's ref in its own namespace (server/thread_envelope.go), and a client
	// answers a card by that ref (evener/sandbox/escalation/resolve routes through
	// sourceForThread). An untranslated "local:<id>" would target the controller's
	// own local source — wrong session on an id collision, source-not-found
	// otherwise — so the cards are rewritten exactly like the nested diagnostic
	// refs. ThreadID is already unnamespaced and stays untouched.
	for index := range thread.Evener.PendingEscalations {
		thread.Evener.PendingEscalations[index].Ref = s.fromRemoteNestedRef(thread.Evener.PendingEscalations[index].Ref)
	}
	// The queue and pending mutations can arrive independently. Left
	// untranslated, a remote-local author would read as
	// this controller's own namespace — wrong session on an id collision,
	// source-not-found otherwise — while the transcript actors beside it are
	// host-qualified.
	for index := range thread.Evener.PendingMutations {
		mutation := &thread.Evener.PendingMutations[index]
		mutation.Actor = s.projectSessionActor(mutation.Actor)
	}
	for index, actor := range thread.Evener.Queue.Actors {
		thread.Evener.Queue.Actors[index] = s.projectSessionActor(actor)
	}
	s.fromRemoteDiagnostics(thread.Evener.Diagnostics)
	// The remote hub stamps its own origin-relative image URLs into the thread;
	// the shared visitor moves every one of them onto the host-qualified
	// controller route the browser fetches them from.
	rewriteThreadImageURLs(s.id, &thread)
	for i := range thread.Turns {
		for j := range thread.Turns[i].Items {
			s.translateItemRefs(&thread.Turns[i].Items[j])
		}
	}
	return thread, nil
}

// fromRemoteNestedRef translates a nested diagnostic ref that names the remote
// hub's own thread namespace and leaves every other ref byte-for-byte unchanged.
// Only "local:" is remappable ("local:<thread>" becomes "<host>:<thread>"); a
// ref in any other namespace is passed through because the controller has no
// mapping for it and must not refuse a whole response over it.
func (s *RemoteHubSource) fromRemoteNestedRef(raw string) string {
	if raw == "" {
		return ""
	}
	ref, err := appwire.ParseRef(raw)
	if err != nil || ref.SourceID != remoteHubNamespace {
		return raw
	}
	return appwire.Ref{SourceID: s.id, ThreadID: ref.ThreadID}.String()
}

func (s *RemoteHubSource) translateItemActor(item *appwire.ThreadItem) {
	if item.Actor != nil && (item.Actor.Kind == "manager" || item.Actor.Kind == "agent") {
		actor := s.projectSessionActor(*item.Actor)
		item.Actor = &actor
	}
}

// Only the ref changes namespace. The author's bare session ID identifies
// the instance that wrote the input even if its stable ref has since moved.
func (s *RemoteHubSource) projectSessionActor(actor appwire.SessionActor) appwire.SessionActor {
	switch actor.Kind {
	case "manager":
		actor.ManagerRef = s.fromRemoteNestedRef(actor.ManagerRef)
	case "agent":
		actor.AgentRef = s.fromRemoteNestedRef(actor.AgentRef)
	}
	return actor
}

// translateItemRefs applies the ref translation every remote item receives: its
// session actor, its authorship refs, and a hub-authored delegate payload's
// child ref.
func (s *RemoteHubSource) translateItemRefs(item *appwire.ThreadItem) {
	s.translateItemActor(item)
	s.translateItemAuthorship(item)
	s.translateItemDelegateRefs(item)
	if item.OutlineMeta != nil && item.OutlineMeta.Delegate != nil && item.OutlineMeta.Delegate.TranscriptRef != "" {
		item.OutlineMeta.Delegate.TranscriptRef = s.fromRemoteRefOrOpaque(item.OutlineMeta.Delegate.TranscriptRef)
	}
}

// translateRawTurnItems translates the item refs in a raw Turn. The enclosing
// carrier rewrites the turn's images (rewriteRawTurnImageURLs), so this visits
// refs only and each visitor runs once.
func (s *RemoteHubSource) translateRawTurnItems(raw json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return raw
	}
	if items, ok := fields["items"]; ok {
		fields["items"] = s.rewriteRawArray(items, s.translateRawItemRefs)
	}
	encoded, _ := json.Marshal(fields)
	return encoded
}

// Visit only the typed item actor, preserving unknown fields and payload strings.
func (s *RemoteHubSource) translateRawItemActor(raw json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields["actor"] == nil {
		return raw
	}
	actor := s.translateRawActor(fields["actor"])
	if bytes.Equal(actor, fields["actor"]) {
		return raw
	}
	fields["actor"] = actor
	encoded, _ := json.Marshal(fields)
	return encoded
}

func (s *RemoteHubSource) translateRawActor(raw json.RawMessage) json.RawMessage {
	var actor map[string]json.RawMessage
	if json.Unmarshal(raw, &actor) != nil || actor == nil {
		return raw
	}
	var kind, ref string
	if json.Unmarshal(actor["kind"], &kind) != nil || (kind != "manager" && kind != "agent") {
		return raw
	}
	field := kind + "Ref"
	if json.Unmarshal(actor[field], &ref) != nil {
		return raw
	}
	actor[field], _ = json.Marshal(s.fromRemoteNestedRef(ref))
	encoded, _ := json.Marshal(actor)
	return encoded
}

// Both the snapshot and its two independent notifications carry authors.
// Only the queue contains bare actors; mutations wrap them like items do.
func (s *RemoteHubSource) translateRawInputActors(fields map[string]json.RawMessage) {
	if mutations, ok := fields["pendingMutations"]; ok {
		fields["pendingMutations"] = s.rewriteRawArray(mutations, s.translateRawItemActor)
	}
	if raw, ok := fields["queue"]; ok {
		var queue map[string]json.RawMessage
		if json.Unmarshal(raw, &queue) == nil && queue["actors"] != nil {
			queue["actors"] = s.rewriteRawArray(queue["actors"], s.translateRawActor)
			fields["queue"], _ = json.Marshal(queue)
		}
	}
}

// translateThreadRaw rewrites a thread object's ref-bearing fields at the JSON
// level, preserving every field this hub does not understand. Round-tripping
// through appwire.Thread would silently drop a field a newer remote hub sent —
// the same reason the notification translator works in RawMessage throughout.
// Source, Evener.Ref and Evener.ParentRef are rewritten; Evener.Capabilities is
// masked to the actions this source can forward, exactly as fromRemoteThread
// masks the snapshot's, so a subscribed client cannot re-enable a mutation from
// a thread-bearing notification that the read path answered as unavailable.
// InstanceID and unknown fields pass through byte-for-byte. The new probe-state
// and crash classification fields are local to the hub that sampled them and
// are removed; the existing running-turn fields keep their established
// notification semantics. Nested session
// handles under Evener (diagnostics job/delegate transcriptRefs, and each
// pendingEscalations entry's ref) are rewritten as well. A delegate item
// payload's own transcript_ref is rewritten by translateRawItemDelegateRefs,
// or translateRawItemCarrier where the frame wraps the item (overlay/upserted),
// since the nested-ref walk does not parse a tool payload.
func (s *RemoteHubSource) translateThreadRaw(raw json.RawMessage, forwarded appwire.ThreadCapabilities) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		// JSON null is not a thread object: pass it through byte-for-byte rather
		// than materializing an empty object and stamping a source on it.
		return raw, nil
	}
	source, err := json.Marshal(s.id)
	if err != nil {
		return nil, err
	}
	fields["source"] = source
	if turns, ok := fields["turns"]; ok {
		fields["turns"] = s.rewriteRawArray(turns, s.translateRawTurnItems)
	}
	if evener, ok := fields["evener"]; ok && len(evener) > 0 {
		var evenerFields map[string]json.RawMessage
		if err := json.Unmarshal(evener, &evenerFields); err != nil {
			return nil, err
		}
		for _, key := range []string{"quietForMs", "probeState", "crashed"} {
			delete(evenerFields, key)
		}
		for _, key := range []string{"ref", "parentRef"} {
			field, ok := evenerFields[key]
			if !ok {
				continue
			}
			var rawRef string
			if err := json.Unmarshal(field, &rawRef); err != nil {
				return nil, err
			}
			if rawRef == "" {
				continue
			}
			translated, err := s.fromRemoteRefString(rawRef)
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(translated)
			if err != nil {
				return nil, err
			}
			evenerFields[key] = encoded
		}
		if rawCapabilities, ok := evenerFields[capabilitiesField]; ok {
			evenerFields[capabilitiesField] = maskRemoteCapabilitiesRaw(rawCapabilities, forwarded)
		}
		if rawEscalations, ok := evenerFields[pendingEscalationsField]; ok && len(rawEscalations) > 0 {
			evenerFields[pendingEscalationsField] = s.translatePendingEscalationsRaw(rawEscalations)
		}
		s.translateRawInputActors(evenerFields)
		encoded, err := json.Marshal(evenerFields)
		if err != nil {
			return nil, err
		}
		fields["evener"] = s.translateNestedRefs(encoded)
	}
	return json.Marshal(fields)
}

// fromRemoteDiagnostics rewrites the session-valued refs nested in a thread's
// diagnostics tree. A delegate's TranscriptRef always names its child session,
// and its ChildRef names that same session the read row's identity keys on, and
// a delegate job's TranscriptRef names the same child session, so all three live
// in the remote hub's "local:" namespace and must move to "<host>:" or a
// controller client would route a child-thread read to the local source — or
// match frames and rows across owners on an id collision. A shell job's
// TranscriptRef is the opaque "job:<id>" ref, preserved byte-for-byte, and
// every bare-id field (sessionId, ownerSessionId, childSessionId, rootSessionId)
// is an id, not a ref, so none is touched.
func (s *RemoteHubSource) fromRemoteDiagnostics(diagnostics *appwire.EvenerDiagnostics) {
	if diagnostics == nil {
		return
	}
	for index := range diagnostics.Delegates {
		diagnostics.Delegates[index].TranscriptRef = s.fromRemoteRefOrOpaque(diagnostics.Delegates[index].TranscriptRef)
		diagnostics.Delegates[index].ChildRef = s.fromRemoteRefOrOpaque(diagnostics.Delegates[index].ChildRef)
	}
	for index := range diagnostics.Jobs {
		diagnostics.Jobs[index].TranscriptRef = s.fromRemoteRefOrOpaque(diagnostics.Jobs[index].TranscriptRef)
	}
}

// fromRemoteRefOrOpaque maps a remote "local:<thread>" ref into the controller
// namespace, but leaves a value this source cannot address — an opaque
// "job:<id>" ref or a project-scoped ref — byte-for-byte rather than failing the
// enclosing thread. It is the single-value counterpart of translateActivityRefs's
// per-key policy.
func (s *RemoteHubSource) fromRemoteRefOrOpaque(raw string) string {
	if raw == "" {
		return ""
	}
	translated, err := s.fromRemoteRefString(raw)
	if err != nil {
		return raw
	}
	return translated
}

// translateOut applies outbound translation to whichever response type embeds
// a Thread, Turn, or ThreadItem: refs are rewritten into the controller
// namespace, thread capabilities are masked to the actions this host's effective
// policy forwards, and every remote-stamped image URL is moved onto the
// host-qualified controller route (see rewriteThreadImageURLs). Responses
// without either (e.g. model/list) pass through unchanged.
//
// The forwarded set is resolved lazily inside the dispatcher, only in the cases
// that carry a thread. A non-thread response never pays for it, and the
// dispatcher has one type switch rather than a pre-scan that must be kept in
// sync with it.
func (s *RemoteHubSource) translateOut(client *appwire.Client, out any) error {
	return s.translateOutWithCapabilities(out, func() appwire.ThreadCapabilities {
		return s.forwardedThreadCapabilitiesFor(client)
	})
}

// translateOutWithForwarded is translateOut over an already-decided capability
// set, for callers that must not consult the host facts (tests, and any future
// path that owns its own effective set).
func (s *RemoteHubSource) translateOutWithForwarded(out any, forwarded appwire.ThreadCapabilities) error {
	return s.translateOutWithCapabilities(out, func() appwire.ThreadCapabilities { return forwarded })
}

func (s *RemoteHubSource) translateOutWithCapabilities(out any, forwarded func() appwire.ThreadCapabilities) error {
	switch response := out.(type) {
	case *appwire.ThreadListResponse:
		// Translate rows independently: a row from a nested remote hub carries a
		// non-local ref this controller cannot address, and that one row must not
		// discard the valid local rows returned alongside it. The unrepresentable
		// row is skipped; every representable row is translated and retained.
		if len(response.Data) == 0 {
			break
		}
		fwd := forwarded()
		translated := make([]appwire.Thread, 0, len(response.Data))
		for index := range response.Data {
			thread, err := s.fromRemoteThread(response.Data[index], fwd)
			if err != nil {
				continue
			}
			thread.Evener.ActiveTurnID = ""
			thread.Evener.ActiveTurnStartedAt = 0
			thread.Evener.QuietForMS = nil
			thread.Evener.ProbeState = ""
			thread.Evener.Crashed = false
			translated = append(translated, thread)
		}
		response.Data = translated
	case *appwire.ThreadReadResponse:
		thread, err := s.fromRemoteThread(response.Thread, forwarded())
		if err != nil {
			return err
		}
		response.Thread = thread
		for i := range response.Overlay {
			s.translateItemRefs(&response.Overlay[i].Item)
		}
		if response.Changes != nil {
			for i := range response.Changes.Items {
				s.translateItemRefs(&response.Changes.Items[i])
				rewriteItemImageURLs(s.id, &response.Changes.Items[i])
			}
			for i := range response.Changes.Turns {
				s.translateTurnItems(&response.Changes.Turns[i])
			}
		}
	case *appwire.ThreadStartResponse:
		thread, err := s.fromRemoteThread(response.Thread, forwarded())
		if err != nil {
			return err
		}
		response.Thread = thread
		s.translateTurnItems(&response.Turn)
	case *appwire.ThreadResumeResponse:
		thread, err := s.fromRemoteThread(response.Thread, forwarded())
		if err != nil {
			return err
		}
		response.Thread = thread
	case *appwire.ThreadForkResponse:
		thread, err := s.fromRemoteThread(response.Thread, forwarded())
		if err != nil {
			return err
		}
		response.Thread = thread
	case *appwire.ThreadClearResponse:
		thread, err := s.fromRemoteThread(response.Thread, forwarded())
		if err != nil {
			return err
		}
		response.Thread = thread
		ref, err := s.fromRemoteRefString(response.Ref)
		if err != nil {
			return err
		}
		response.Ref = ref
	case *appwire.ThreadTurnsListResponse:
		for index := range response.Data {
			s.translateTurnItems(&response.Data[index])
		}
	case *appwire.ThreadTurnItemsListResponse:
		for index := range response.Data {
			s.translateItemRefs(&response.Data[index])
			rewriteItemImageURLs(s.id, &response.Data[index])
		}
	case *appwire.TurnStartResponse:
		s.translateTurnItems(&response.Turn)
	case *appwire.EvenerSubagentPreviewResponse:
		for index := range response.Items {
			s.translateItemRefs(&response.Items[index])
			rewriteItemImageURLs(s.id, &response.Items[index])
		}
	case *appwire.ThreadHistoryItemsFetchResponse:
		for index := range response.Items {
			s.translateItemRefs(&response.Items[index])
			rewriteItemImageURLs(s.id, &response.Items[index])
		}
	case *appwire.SessionActivitySummary:
		page := appwire.SessionActivityPage{Issues: response.Issues}
		if err := s.translateSessionActivity(&response.Context, &page); err != nil {
			return err
		}
		response.Issues = page.Issues
		return nil
	case *appwire.SessionDelegatesResponse:
		refs := make([]*string, 0, 3*len(response.Delegates))
		for i := range response.Delegates {
			row := &response.Delegates[i]
			refs = append(refs, &row.OwnerRef, &row.RootRef, &row.ChildRef)
		}
		return s.translateSessionActivity(&response.Context, &response.Page, refs...)
	case *appwire.SessionJobsResponse:
		refs := make([]*string, 0, len(response.Jobs))
		for i := range response.Jobs {
			row := &response.Jobs[i]
			refs = append(refs, &row.OwnerRef)
			row.TranscriptRef = s.fromRemoteRefOrOpaque(row.TranscriptRef)
		}
		return s.translateSessionActivity(&response.Context, &response.Page, refs...)
	case *appwire.SessionWatchesResponse:
		refs := make([]*string, 0, 3*len(response.Watches))
		for i := range response.Watches {
			row := &response.Watches[i]
			refs = append(refs, &row.OwnerRef, &row.ReceiverRef, &row.SourceRef)
		}
		return s.translateSessionActivity(&response.Context, &response.Page, refs...)
	case *appwire.JobsListResponse:
		response.Data = s.translateActivityRefs(response.Data)
	case *appwire.JobsGetResponse:
		response.Data.OwnerRef = s.translateNestedRef(response.Data.OwnerRef)
		response.Data.TranscriptRef = s.translateNestedRef(response.Data.TranscriptRef)
	case *appwire.JobsOutputResponse:
		// The output page's job rider is the same projection jobs/get returns,
		// so its refs translate by the same rule; page bytes and omitted riders
		// (older daemons) pass through untouched.
		if job := response.Data.Job; job != nil {
			job.OwnerRef = s.translateNestedRef(job.OwnerRef)
			job.TranscriptRef = s.translateNestedRef(job.TranscriptRef)
		}
	}
	return nil
}

// translateActivityRefs rewrites the session refs embedded in a remote hub's
// jobs/list response.
//
// The current shape is a decoded activity tree: JobsListResponse.Data is `any`,
// so the wire tree arrives as nested map[string]any/[]any rather than typed
// appwire.JobActivity* nodes. The walk follows ONLY the structural containers
// JobActivityTree declares (root, entries, job, delegate, delegate.child) and
// rewrites ONLY the ref fields those nodes declare (a session's ref; a job's
// ownerRef and transcriptRef; a delegate's childRef). No other key is ever
// treated as a ref, so a key literally named "ref" or
// "transcriptRef" inside an opaque payload — a delegate's message or
// structuredResult, which are json.RawMessage on the typed struct, or an
// undeclared key such as a delegate-level "transcriptRef" (JobActivityDelegate
// has no such field) — survives byte-for-byte.
//
// The walk runs ONLY on a payload recognized as an activity tree
// (activityTreeRecognized) AND decodable as a complete appwire.JobActivityTree
// (activityTreeDecodable). A container name outside a tree is just data, and
// descending into an unrecognized object would re-point a ref inside a payload
// this source does not understand: a payload that fails recognition — an empty
// object, an object carrying `root` without its required fields, a payload whose
// required fields carry another type, or any unrelated object — is returned as
// the `any` value it arrived as, never rewritten. So is a payload that satisfies
// the discriminator test but is still malformed as a tree — `entries` as an
// object rather than an array, a declared container of the wrong type, a
// `revision` too large for a uint64 — because the wire contract this walk
// follows is the typed tree, not the two discriminator fields.
//
// An older daemon may still answer with the retired flat array of EvenerJobInfo
// (docs/appwire-protocol.md, evener/jobs/list); that shape is translated by the
// same declared-field policy as the tree's job nodes.
//
// A value that does not parse as a session ref (an opaque "job:" ref, a bare
// id from an older daemon, or a nested non-local ref) is left untouched rather
// than failing the whole list.
func (s *RemoteHubSource) translateActivityRefs(value any) any {
	switch node := value.(type) {
	case map[string]any:
		if !activityTreeRecognized(node) || !activityTreeDecodable(node) {
			return value
		}
		s.translateActivitySession(node["root"])
	case []any:
		s.translateLegacyJobRefs(node)
	}
	return value
}

// activityTreeRecognized reports whether a decoded jobs/list object is the
// activity-tree shape, by the required fields and their types. The wire types
// state them: JobActivityTree.Revision is a uint64, and neither it nor
// JobActivityTree.Root, JobActivitySession.SessionID, or JobActivitySession.Ref
// carries omitempty, so a tree the Go encoder wrote always carries `revision` as
// a JSON number and `root` as an object with `sessionId` and `ref` as strings.
//
//   - `revision` must be a JSON number holding a non-negative integer. A string,
//     an object, an array, a negative number, or a fractional number is not a
//     revision, so the payload is not a tree.
//   - `root` must be a JSON object carrying `sessionId` and `ref` as strings.
//     Both may be empty: the encoder emits them unconditionally.
//
// Nothing else is constrained, so a newer remote hub may add fields this
// controller does not know and the tree stays recognizable; the walk itself only
// touches the ref fields the declared nodes own. "It decoded without error" is
// deliberately not the test: `{}` and any unrelated object decode with no error,
// and they are exactly the payloads that must reach the controller untouched.
// Recognition is a cheap first gate only; activityTreeDecodable supplies the
// other half of the boundary, so a payload this test accepts but the typed tree
// rejects is still passed through untouched.
//
// The value is the generic decode of the wire response (appwire.Client decodes
// JobsListResponse.Data with json.Unmarshal), so a JSON number arrives as a
// float64.
func activityTreeRecognized(node map[string]any) bool {
	revision, ok := node["revision"].(float64)
	if !ok || revision < 0 || revision != math.Trunc(revision) {
		return false
	}
	root, ok := node["root"].(map[string]any)
	if !ok {
		return false
	}
	if _, ok := root["sessionId"].(string); !ok {
		return false
	}
	_, ok = root["ref"].(string)
	return ok
}

// activityTreeDecodable reports whether a payload that already passed
// activityTreeRecognized also decodes as a complete appwire.JobActivityTree.
//
// The discriminator test pins only `revision` and `root`, but the walk follows
// every container JobActivityTree declares (root/entries/job/delegate/child)
// and rewrites the ref fields those nodes own. A payload can satisfy the
// discriminators and still be malformed as a tree — `entries` an object where
// the wire type is a []JobActivityEntry, a declared node carrying another type,
// a `revision` that overflows the uint64 field. Walking such a payload re-points
// a ref inside a value this source does not understand, which is precisely what
// the recognition boundary exists to prevent; only the typed contract decides
// whether the walk may descend at all.
//
// The decode is a GATE, never a translation: the value the walk operates on
// stays the decoded map so every key the typed struct does not declare survives
// byte-for-byte. Re-encoding the struct would drop those keys and break the
// pass-through guarantee for recognized trees. JobsListResponse.Data is `any`,
// so the payload arrives as a generic value; the round trip through json.Marshal
// is what reaches the typed decoder.
func activityTreeDecodable(node map[string]any) bool {
	encoded, err := json.Marshal(node)
	if err != nil {
		return false
	}
	var tree appwire.JobActivityTree
	return json.Unmarshal(encoded, &tree) == nil
}

// translateLegacyJobRefs rewrites the declared ref field of each element of the
// retired flat jobs array. EvenerJobInfo's only ref-valued field is
// transcriptRef: a session ref or the opaque "job:<id>" for a shell job.
// Every other key is an id, not an address, so only
// transcriptRef is a candidate and translateActivityRefField leaves a value it
// cannot address (a bare id, an opaque "job:" ref) untouched.
func (s *RemoteHubSource) translateLegacyJobRefs(jobs []any) {
	for _, job := range jobs {
		entry, ok := job.(map[string]any)
		if !ok {
			continue
		}
		s.translateActivityRefField(entry, "transcriptRef")
	}
}

// translateActivitySession rewrites one JobActivitySession node: its own ref,
// then each entry's job or delegate.
func (s *RemoteHubSource) translateActivitySession(value any) {
	session, ok := value.(map[string]any)
	if !ok {
		return
	}
	s.translateActivityRefField(session, "ref")
	for _, entry := range activityChildren(session["entries"]) {
		s.translateActivityEntry(entry)
	}
}

// translateActivityEntry rewrites one JobActivityEntry node by dispatching to
// its job or delegate child.
func (s *RemoteHubSource) translateActivityEntry(value any) {
	entry, ok := value.(map[string]any)
	if !ok {
		return
	}
	s.translateActivityJob(entry["job"])
	s.translateActivityDelegate(entry["delegate"])
}

// translateActivityJob rewrites the ref fields one JobActivityJob node
// declares: its owner session ref and its opaque "job:<id>" transcript ref.
func (s *RemoteHubSource) translateActivityJob(value any) {
	job, ok := value.(map[string]any)
	if !ok {
		return
	}
	s.translateActivityRefField(job, "ownerRef")
	s.translateActivityRefField(job, "transcriptRef")
}

// translateActivityDelegate rewrites a JobActivityDelegate node's childRef,
// then recurses into its child session. The delegate node declares childRef as
// its only ref field (appwire.JobActivityDelegate), so a delegate-level
// "transcriptRef" is not a declared address and is deliberately left
// byte-for-byte. The wire type has no turn containers.
func (s *RemoteHubSource) translateActivityDelegate(value any) {
	delegate, ok := value.(map[string]any)
	if !ok {
		return
	}
	s.translateActivityRefField(delegate, "childRef")
	s.translateActivitySession(delegate["child"])
}

// translateActivityRefField rewrites one declared ref field in place when its
// value parses as a remote session ref. A non-string, an empty value, or a
// value this source cannot address (an opaque "job:" ref, a nested non-local
// ref, a bare id) is left exactly as it arrived.
func (s *RemoteHubSource) translateActivityRefField(node map[string]any, key string) {
	raw, ok := node[key].(string)
	if !ok || raw == "" {
		return
	}
	if translated, err := s.fromRemoteRefString(raw); err == nil {
		node[key] = translated
	}
}

// activityChildren returns a decoded JSON array, or nil for any other shape.
func activityChildren(value any) []any {
	children, _ := value.([]any)
	return children
}
