package agent

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

const oneTurnPreviewBatchMaxBytes = 48 << 10

func hasExplicitToolOutputLimitInMap(limits map[string]schema.ToolOutputLimit, toolName string) bool {
	if len(limits) == 0 {
		return false
	}
	lim, ok := limits[toolName]
	return ok && (lim.MaxChars > 0 || lim.MaxLines > 0 || lim.Strategy != "")
}

func (s *Session) hasExplicitToolOutputLimit(toolName string) bool {
	if s == nil {
		return false
	}
	return hasExplicitToolOutputLimitInMap(s.cfg.ToolOutputLimits, toolName)
}

// stageToolOutputFold prepares a bounded one-turn uncached full-output preview
// on foreground shell and >6 KiB grep results without mutating res.Output (so
// saved transcripts and direct tool callers retain the exact registry output).
func (s *Session) stageToolOutputFold(call llm.ToolCallData, res *tool.ExecResult, outputRef string) string {
	if s == nil || res == nil || res.IsError || res.Rejected || len(res.ImageData) > 0 {
		return outputRef
	}
	if s.hasExplicitToolOutputLimit(call.Name) {
		res.UncachedTurnOutput = ""
		return outputRef
	}

	if call.Name == "grep" {
		raw := res.RecoverableOutput
		if raw == "" {
			raw = res.Output
		}
		if len(raw) > contextmgr.OneTurnGrepFoldMinBytes {
			navRef := outputRef
			if navRef == "" {
				if minted, err := s.putArtifact(raw); err == nil {
					navRef = minted
					outputRef = minted
				}
			}
			if navRef != "" {
				var interventionSuffix string
				if res.RecoverableOutput != "" && strings.HasPrefix(res.FullOutput, res.RecoverableOutput) && len(res.FullOutput) > len(res.RecoverableOutput) {
					interventionSuffix = res.FullOutput[len(res.RecoverableOutput):]
				}
				footer := artifactTranscriptFooter(navRef) + interventionSuffix
				res.EphemeralPostFold = jobview.InlineDigest(raw, int64(len(raw)), 0, 0, shelltool.DefaultMaxChars, navRef) + "\n" + footer
				res.UncachedTurnOutput = jobview.OneTurnPreview(raw, int64(len(raw)), 0, navRef, footer)
			}
		}
	}
	return outputRef
}

// stageLiveToolResultParts builds the live model-history ContentPart slice for
// a tool round (replacing >6 KiB grep outputs with their compact digest in
// s.history while leaving persistedParts untouched) and records up to 48 KiB of
// one-turn previews in s.pendingToolPreviews in natural calls[i] order.
func (s *Session) stageLiveToolResultParts(results []tool.ExecResult, parts []llm.ContentPart) []llm.ContentPart {
	if s == nil || len(parts) == 0 {
		return parts
	}
	var live []llm.ContentPart
	var staged map[string]string
	usedBytes := 0
	for i := range parts {
		p := parts[i]
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || i >= len(results) {
			continue
		}
		r := results[i]
		if r.IsError {
			continue
		}
		if r.EphemeralPostFold != "" {
			if live == nil {
				live = slices.Clone(parts)
			}
			tr := *p.ToolResult
			tr.Content = r.EphemeralPostFold
			live[i].ToolResult = &tr
			live[i].SchemaDisclosureKeys = nil
		}
		if r.UncachedTurnOutput != "" && p.ToolResult.ToolCallID != "" {
			if usedBytes+len(r.UncachedTurnOutput) <= oneTurnPreviewBatchMaxBytes || usedBytes == 0 {
				if staged == nil {
					staged = make(map[string]string)
				}
				staged[p.ToolResult.ToolCallID] = r.UncachedTurnOutput
				usedBytes += len(r.UncachedTurnOutput)
			}
		}
	}
	if len(staged) > 0 {
		s.mu.Lock()
		if s.pendingToolPreviews == nil {
			s.pendingToolPreviews = staged
		} else {
			maps.Copy(s.pendingToolPreviews, staged)
		}
		s.mu.Unlock()
	}
	if live != nil {
		return live
	}
	return parts
}

func (s *Session) snapshotPendingToolPreviewsLocked() map[string]string {
	if len(s.pendingToolPreviews) == 0 {
		return nil
	}
	return maps.Clone(s.pendingToolPreviews)
}

func (s *Session) clearPendingToolPreviewsLocked() {
	if len(s.pendingToolPreviews) == 0 {
		return
	}
	clear(s.pendingToolPreviews)
}

func (s *Session) prunePendingToolPreviewsLocked() {
	if len(s.pendingToolPreviews) == 0 {
		return
	}
	surviving := make(map[string]struct{}, len(s.pendingToolPreviews))
	for i := range s.history {
		t := &s.history[i]
		if t.Kind != schema.TurnToolResults {
			continue
		}
		for _, p := range t.Message.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID != "" {
				if _, tracked := s.pendingToolPreviews[p.ToolResult.ToolCallID]; tracked {
					surviving[p.ToolResult.ToolCallID] = struct{}{}
				}
			}
		}
	}
	for id := range s.pendingToolPreviews {
		if _, ok := surviving[id]; !ok {
			delete(s.pendingToolPreviews, id)
		}
	}
}

func previewStarvesThinkingBudget(profile *provider.Profile, req llm.Request, budget llm.TokenBudget) bool {
	if req.UncachedTailMessages <= 0 || !budget.LimitedOutput || req.MaxTokens == nil || *req.MaxTokens > llm.MinimumThinkingBudgetTokens || profile == nil {
		return false
	}
	res := profile.Resolved()
	if res.Protocol != registry.ProtocolAnthropic || req.ReasoningEffort == nil || *req.ReasoningEffort == "" || *req.ReasoningEffort == llm.ReasoningEffortNone {
		return false
	}
	shape := registry.StringValue(res.Caps.ThinkingShape)
	return (shape == "budget" || shape == "budget+effort") && llm.ReasoningBudget(*req.ReasoningEffort) > 0
}

// tryOverlayPendingToolPreviews attempts to overlay unconsumed one-turn tool
// previews onto a built digest request, billing the preview's incremental cost
// on top of the digest request's full-history estimate so a provider-measured
// baseline with too little headroom declines it. When the preview exceeds the
// route's input/context limits or leaves too little output room for Anthropic
// budget thinking, it declines without clearing pendingToolPreviews so a larger
// fallback route can still evaluate the preview.
func (s *Session) tryOverlayPendingToolPreviews(profile *provider.Profile, route model.Route, baseReq llm.Request, turns []schema.Turn, previews map[string]string) (llm.Request, llm.TokenBudget, bool) {
	overlaidMsgs, uncachedTail := replay.OverlayPendingToolPreviewsMessages(baseReq.Messages, turns, previews)
	if uncachedTail <= 0 {
		return llm.Request{}, llm.TokenBudget{}, false
	}
	cand := baseReq
	cand.Messages = overlaidMsgs
	cand.UncachedTailMessages = uncachedTail
	cand.HistoryMode = llm.HistoryModeFullHistory
	cand.PreviousResponseID = ""
	cand.ConversationID = ""
	cand.Continuation = nil
	cand = route.WithInputEstimate(cand)
	if baseReq.FullHistoryInputTokensEstimate > 0 {
		if baseReq.InputTokensEstimate == 0 {
			baseReq = route.WithInputEstimate(baseReq)
		}
		previewDelta := max(0, cand.InputTokensEstimate-baseReq.InputTokensEstimate)
		cand.FullHistoryInputTokensEstimate = max(baseReq.FullHistoryInputTokensEstimate+previewDelta, cand.InputTokensEstimate)
	} else {
		cand.FullHistoryInputTokensEstimate = cand.InputTokensEstimate
	}
	admitted, ovBudget, err := route.Admit(cand)
	if err != nil || previewStarvesThinkingBudget(profile, admitted, ovBudget) {
		return llm.Request{}, llm.TokenBudget{}, false
	}
	return admitted, ovBudget, true
}

func extractLiveArtifactRef(raw string, store artifactStore) (body, ref string, total int64, ok bool) {
	if store == nil {
		return "", "", 0, false
	}
	idx := strings.LastIndex(raw, "\nFull output: artifact:")
	if idx < 0 {
		return "", "", 0, false
	}
	tail := raw[idx+len("\nFull output: "):]
	if lineEnd := strings.IndexByte(tail, '\n'); lineEnd >= 0 {
		tail = tail[:lineEnd]
	}
	candidate := strings.TrimSpace(tail)
	if !strings.HasPrefix(candidate, "artifact:") {
		return "", "", 0, false
	}
	f, err := store.Open(candidate)
	if err != nil {
		return "", "", 0, false
	}
	size := int64(idx)
	if fi, stErr := f.Stat(); stErr == nil && fi.Size() > size {
		size = fi.Size()
	}
	_ = f.Close()
	return raw[:idx], candidate, size, true
}

// foldTranscriptGrepResults resolves retained artifacts and renders digests
// for the contextmgr transcript grep fold of restored or inherited history.
func foldTranscriptGrepResults(
	recovered conversation.Recovery,
	foldAll bool,
	limits map[string]schema.ToolOutputLimit,
	store artifactStore,
) []schema.Turn {
	turns := recovered.Turns
	if len(turns) == 0 || hasExplicitToolOutputLimitInMap(limits, "grep") {
		return turns
	}
	lastConsuming := len(turns)
	if !foldAll {
		lastConsuming = contextmgr.LastConsumingTurnIndex(turns)
		if lastConsuming <= 0 {
			return turns
		}
	}
	return contextmgr.FoldTranscriptGrepResults(
		turns,
		recovered.PublicOrdinals(),
		lastConsuming,
		func(raw string, publicOrdinal int) (string, bool) {
			if cleanBody, artRef, artSize, live := extractLiveArtifactRef(raw, store); live {
				return jobview.InlineDigest(cleanBody, artSize, 0, 0, shelltool.DefaultMaxChars, artRef) + "\n" + artifactTranscriptFooter(artRef), false
			}
			return jobview.TranscriptTurnDigest(raw, publicOrdinal, shelltool.DefaultMaxChars), true
		},
	)
}

type artifactStore interface {
	Put([]byte) (string, error)
	Open(string) (*os.File, error)
	Close() error
}

var _ artifactStore = (*artifactstore.Store)(nil)

// sessionArtifactStoreCacheDir is the second base the store falls back to. It is
// a seam only so a test can name it; production reads the user cache dir.
var sessionArtifactStoreCacheDir = os.UserCacheDir

// newSessionArtifactStore creates the store that retains full tool output. The
// process temp dir is tried first and the user cache dir only after it fails,
// so a working temp dir costs one call and no cache-directory filesystem probe.
// The live reason the temp dir fails is an inherited TMPDIR pointing at a session
// container that has been deleted.
func newSessionArtifactStore() (artifactStore, error) {
	return sessionArtifactStoreFactory()
}

// sessionArtifactStoreFactory is the seam a test replaces to make store
// creation fail. Production resolves the bases itself.
var sessionArtifactStoreFactory = func() (artifactStore, error) {
	store, tempErr := artifactstore.New("")
	if tempErr == nil {
		return store, nil
	}
	cache, cacheErr := sessionArtifactStoreCacheDir()
	if cacheErr != nil {
		return nil, errors.Join(tempErr, cacheErr)
	}
	store, cacheErr = artifactstore.New(cache)
	if cacheErr != nil {
		return nil, errors.Join(tempErr, cacheErr)
	}
	return store, nil
}

// resolveArtifactStore resolves the store a session retains full tool output
// in, reporting whether the session owns what it returns. A non-nil supplied
// store is adopted as-is; an inherited nil means the tree's retention is
// degraded, so no new store is created. Full-output retention is a
// convenience — retainToolArtifact already degrades to retention_failed when a
// Put fails — so a store that cannot be created leaves the session running
// without one, with the cause returned for its session-start warning. The live
// cause is a TMPDIR that outlived the directory it named.
func resolveArtifactStore(supplied artifactStore, inherited bool) (store artifactStore, owns bool, err error) {
	if supplied != nil {
		// A supplied store always wins: the session adopts it without owning it,
		// whether a caller configured it or a parent runtime handed it down.
		return supplied, false, nil
	}
	if inherited {
		// The parent handed this session its store and has none: the tree's
		// retention is degraded, and the child must not mint its own.
		return nil, false, nil
	}
	created, err := newSessionArtifactStore()
	if err != nil {
		return nil, false, err
	}
	return created, true, nil
}

// bufferArtifactStoreWarning queues the session-start notice for a store that
// could not be created. Like every other construction-time diagnostic it waits
// for SESSION_START, the stream's promised first event.
func (s *Session) bufferArtifactStoreWarning(err error) {
	if err == nil {
		return
	}
	s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{
		Message: fmt.Sprintf("full tool output will not be retained: %v", err),
		Code:    "artifact_store_unavailable",
	})
}

func (s *Session) retainToolArtifact(res *tool.ExecResult) string {
	if res == nil || !res.Truncated {
		return ""
	}
	if res.ArtifactRetentionHandled {
		return res.PreRetainedArtifactRef
	}
	// A nil store is the degraded session: its retention is unavailable for the
	// same reason a failed Put is, so both take the same tail.
	ref, err := s.putArtifact(res.RecoverableOutput)
	if err != nil {
		res.Output += "\n[retention_failed: full output could not be retained]"
		return ""
	}
	res.Output += "\n" + artifactTranscriptFooter(ref) + s.artifactsFooterHint(ref)
	return ref
}

// artifactsFooterHint names the in-code analysis path on retained-output
// footers whenever run_code is registered.
func (s *Session) artifactsFooterHint(ref string) string {
	if s == nil || s.reg == nil || s.reg.Get("run_code") == nil {
		return ""
	}
	return "\nOr analyze in run_code: await artifacts.search(\"" + ref + "\", \"<pattern>\", { limit, contextLines })"
}

func artifactTranscriptFooter(ref string) string {
	return "Full output: " + ref + "\nRead with: read_transcript(transcript_ref=\"" + ref + "\")"
}

// putArtifact stores recoverable output, reporting a degraded session (no
// store) as the same failure a missing store produces on write.
func (s *Session) putArtifact(data string) (string, error) {
	if s.artifactStore == nil {
		return "", artifactstore.ErrExpired
	}
	return s.artifactStore.Put([]byte(data))
}
