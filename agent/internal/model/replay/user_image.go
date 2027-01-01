package replay

import (
	"slices"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// MessageHasUserImage reports whether m is a user message carrying an image
// attachment.
func MessageHasUserImage(m llm.Message) bool {
	return m.Role == llm.RoleUser && slices.ContainsFunc(m.Content, func(p llm.ContentPart) bool {
		return p.Kind == llm.ContentImage && p.Image != nil
	})
}

// ProjectUserImagesForTarget omits historical images from the outbound copy
// for targets that exclude or have rejected image input. Opening and steered
// attachments stay in the request so the provider can answer or refuse them.
// rejected reports that the provider/model pair rejected user-image history;
// carriesImages reports that the in-flight turn's input carried images.
func ProjectUserImagesForTarget(profile *provider.Profile, messages []llm.Message, turns []schema.Turn, scope Scope, rejected, carriesImages bool) []llm.Message {
	if profile == nil {
		return messages
	}
	if !rejected && !llm.RowRulesOutImages(profile.Resolved()) {
		return messages
	}
	if !slices.ContainsFunc(messages, MessageHasUserImage) {
		return messages
	}
	// from is the message index just past the opening prompt of the in-flight
	// turn. scope.Boundaries.Image, unlike scope.Boundaries.InFlight, stays at
	// the opening turn across a model switch picked during a quota wait
	// (#7719): the opening prompt itself sits before it and is retained by
	// keep below, while steering images after it stay at i >= from.
	from := len(Expand(turns[:min(max(scope.Boundaries.Image, 0), len(turns))], scope))
	keep := -1
	if carriesImages {
		for i := from - 1; i >= 0; i-- {
			if MessageHasUserImage(messages[i]) {
				keep = i
				break
			}
		}
	}
	return withoutHistoricalUserImages(messages, from, keep)
}

// ProjectUserImagesForRetry elides every user image from messages for a retry
// after a provider rejected user-image history. It reports false when the
// in-flight turn itself carries images — the opening prompt or steering
// admitted since it started — because a retry without either would answer a
// different question. carriesImages reports that the turn's input carried
// images. messages is returned unchanged when no user image is present.
func ProjectUserImagesForRetry(messages []llm.Message, turns []schema.Turn, scope Scope, carriesImages bool) ([]llm.Message, bool) {
	from := min(max(scope.Boundaries.Image, 0), len(turns))
	if carriesImages || slices.ContainsFunc(turns[from:], func(t schema.Turn) bool { return MessageHasUserImage(t.Message) }) {
		return messages, false
	}
	return withoutHistoricalUserImages(messages, len(messages), -1), true
}

func withoutHistoricalUserImages(messages []llm.Message, from, keep int) []llm.Message {
	var out []llm.Message
	for i := range messages {
		if i >= from || i == keep || !MessageHasUserImage(messages[i]) {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		out[i] = withoutUserImageParts(messages[i])
	}
	if out == nil {
		return messages
	}
	return out
}

// withoutUserImageParts copies m without its image payloads. A message that
// held nothing else keeps one machinery note naming the omission, so the
// outbound conversation never carries an empty user message.
func withoutUserImageParts(m llm.Message) llm.Message {
	kept := make([]llm.ContentPart, 0, len(m.Content))
	for _, p := range m.Content {
		if p.Kind == llm.ContentImage && p.Image != nil {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		kept = append(kept, llm.MachineryText("[attachment omitted: the selected model does not accept image input]"))
	}
	m.Content = kept
	return m
}
