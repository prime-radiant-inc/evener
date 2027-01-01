package replay

import (
	"context"
	"crypto/sha256"
	"maps"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Local encoding can differ from the endpoint's normalization. Remember the
// successful cutoff for that image set as well as the advertised limit, without
// retaining the images themselves. Tool results have immutable call identities.
type ImageBudget struct {
	limit int
	tools []toolImageSize
	users [][sha256.Size]byte
}

type toolImageSize struct {
	callID string
	bytes  int
}

type ImageBatch struct {
	tools []toolImageSize
	users [][sha256.Size]byte
	total int
}

// ImageBudget returns an immutable snapshot so wire normalization can run
// outside the session lock.
func (m *Media) ImageBudget(target registry.Resolved) (ImageBudget, bool) {
	budget, known := m.imageBudgets[NativeImageUnsupportedKey{Provider: target.Instance, Model: target.ModelID}]
	return budget, known
}

// RememberImageBudget records the suffix that succeeded after a smaller retry.
func (m *Media) RememberImageBudget(target registry.Resolved, batch ImageBatch, dropped, limit int) {
	if m.imageBudgets == nil {
		m.imageBudgets = make(map[NativeImageUnsupportedKey]ImageBudget)
	}
	key := NativeImageUnsupportedKey{Provider: target.Instance, Model: target.ModelID}
	m.imageBudgets[key] = ImageBudget{limit: limit, tools: batch.tools[dropped:], users: batch.users}
}

// RecordMeasuredImages takes ownership of the IDs in the accepted token measurement.
func (m *Media) RecordMeasuredImages(sent []string) {
	m.measuredToolImages = sent
}

// MeasuredImages returns the immutable IDs covered by the last measurement.
func (m *Media) MeasuredImages() []string {
	return m.measuredToolImages
}

func MeasureImages(protocol string, messages []llm.Message) ImageBatch {
	var batch ImageBatch
	for _, m := range messages {
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentImage:
				if img := p.Image; img != nil {
					batch.total += llm.ImageWireBytes(protocol, img.Data, img.MediaType)
					batch.users = append(batch.users, sha256.Sum256(img.Data))
				}
			case llm.ContentToolResult:
				if tr := p.ToolResult; tr != nil && len(tr.ImageData) > 0 && llm.IsImageMediaType(tr.ImageMediaType) {
					n := llm.ImageWireBytes(protocol, tr.ImageData, tr.ImageMediaType)
					batch.tools = append(batch.tools, toolImageSize{tr.ToolCallID, n})
					batch.total += n
				}
			}
		}
	}
	return batch
}

// The newest tool image and every user attachment are protected.
func (b ImageBatch) DropCount(start, excess int) int {
	i := start
	for excess > 0 && i+1 < len(b.tools) {
		excess -= b.tools[i].bytes
		i++
	}
	return i
}

type toolImageOmission struct {
	original, projected *llm.ToolResultData
}

type OmittedToolImages map[string]toolImageOmission

func OmitOldestToolImages(messages []llm.Message, count int) ([]llm.Message, OmittedToolImages) {
	if count == 0 {
		return messages, nil
	}
	omitted := make(OmittedToolImages, count)
	out := slices.Clone(messages)
	for i, m := range messages {
		copied := false
		for j, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 || !llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				continue
			}
			if !copied {
				out[i].Content = slices.Clone(m.Content)
				copied = true
			}
			tr := *p.ToolResult
			tr.ImageData, tr.ImageMediaType = nil, ""
			appendToolResultNote(&tr, "[tool image omitted: provider image byte limit]")
			out[i].Content[j].ToolResult = &tr
			omitted[tr.ToolCallID] = toolImageOmission{original: p.ToolResult, projected: &tr}
			count--
			if count == 0 {
				return out, omitted
			}
		}
	}
	return out, omitted
}

// imageByteRetryLimit bounds the smaller requests after one aggregate image
// byte rejection.
const imageByteRetryLimit = 3

// ImageByteRetry owns the state of the bounded smaller requests after a
// provider rejects a request for exceeding its image byte budget: the
// measured batch, cumulative dropped count and tool images omitted from the
// primary request.
type ImageByteRetry struct {
	batch    ImageBatch
	omitted  OmittedToolImages
	dropped  int
	attempts int
}

// NewImageByteRetry measures messages once and starts the retry sequence.
// omitted carries the tool images already omitted from the primary request.
func NewImageByteRetry(protocol string, messages []llm.Message, omitted OmittedToolImages) *ImageByteRetry {
	return &ImageByteRetry{batch: MeasureImages(protocol, messages), omitted: omitted}
}

// Next projects the next smaller request for a rejection reporting used image
// bytes against limit. It reports whether a retry is due and the cumulative
// omissions for the primary request. Only a primary request merges newly
// omitted images with its earlier omissions; the previous map stays intact.
// The request is left untouched when no further tool image can be dropped, the
// retry limit is reached, or ctx is canceled.
func (r *ImageByteRetry) Next(ctx context.Context, request *llm.Request, used, limit int, primary bool) (OmittedToolImages, bool) {
	if r.attempts >= imageByteRetryLimit {
		return r.omitted, false
	}
	next := r.batch.DropCount(r.dropped, used-limit)
	if next == r.dropped || ctx.Err() != nil {
		return r.omitted, false
	}
	var newlyOmitted OmittedToolImages
	request.Messages, newlyOmitted = OmitOldestToolImages(request.Messages, next-r.dropped)
	r.dropped = next
	r.attempts++
	if primary {
		maps.Copy(newlyOmitted, r.omitted)
		r.omitted = newlyOmitted
	}
	return r.omitted, true
}

// RememberImageBudget records the cutoff that succeeded for target. The
// caller holds the session lock and calls it only after the reduced request
// succeeds, so a failed retry never narrows the recorded budget. It returns
// the cumulative count of tool images omitted from the request.
func (r *ImageByteRetry) RememberImageBudget(m *Media, target registry.Resolved, limit int) int {
	m.RememberImageBudget(target, r.batch, r.dropped, limit)
	return r.dropped
}

// Price appended turns with the same results the model will see.
func (omitted OmittedToolImages) ForEstimate(history []schema.Turn) []schema.Turn {
	var out []schema.Turn
	for i := range history {
		parts := history[i].Message.Content
		copied := false
		for j, p := range parts {
			if p.ToolResult == nil {
				continue
			}
			change, ok := omitted[p.ToolResult.ToolCallID]
			if !ok {
				continue
			}
			if out == nil {
				out = slices.Clone(history)
			}
			if !copied {
				out[i].Message.Content = slices.Clone(parts)
				copied = true
			}
			out[i].Message.Content[j].ToolResult = change.projected
		}
	}
	if out == nil {
		return history
	}
	return out
}

// Price only images that changed from visible to omitted. Subtracting every
// omission would credit the same old images again on every follow-up.
func (omitted OmittedToolImages) MeasuredSavings(target registry.Resolved, sent []string) int {
	estimator := llm.TokenPartEstimatorFor(target)
	var before, after llm.TokenParts
	for _, id := range sent {
		if change, ok := omitted[id]; ok {
			m := llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: change.original}}}
			before = before.Add(estimator.Parts(m))
			m.Content[0].ToolResult = change.projected
			after = after.Add(estimator.Parts(m))
		}
	}
	return before.Total() - after.Total()
}

func (budget ImageBudget) Project(protocol string, messages []llm.Message) ([]llm.Message, OmittedToolImages) {
	batch := MeasureImages(protocol, messages)
	drop := batch.DropCount(0, batch.total-budget.limit)
	// While the accepted images are still present, appending images can
	// displace older ones but cannot make a rejected image fit again.
	start := slices.Index(batch.tools, budget.tools[0])
	end := start + len(budget.tools)
	if start >= 0 && end <= len(batch.tools) && slices.Equal(batch.tools[start:end], budget.tools) &&
		len(batch.users) >= len(budget.users) && slices.Equal(batch.users[:len(budget.users)], budget.users) {
		if end == len(batch.tools) && len(batch.users) == len(budget.users) {
			drop = start
		} else {
			drop = max(start, drop)
		}
	}
	return OmitOldestToolImages(messages, drop)
}
