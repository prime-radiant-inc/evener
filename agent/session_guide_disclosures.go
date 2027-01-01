package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

var autoDisclosedGuideSkills = [5]string{
	skill.RunningJobsSkillName,
	skill.ReadingTranscriptsSkillName,
	skill.UsingWorktreesSkillName,
	skill.UsingCodeModeSkillName,
	skill.WritingCodeWorkflowsSkillName,
}

type toolRoundDisclosures struct {
	guideWants         [5]bool
	skillNames         []string
	jobLeadNote        string
	needReadTranscript bool
	needDelegateSend   bool
}

func (d *toolRoundDisclosures) delegateStarted(note string, overwriteNote bool) {
	d.guideWants[0] = true
	d.needReadTranscript = true
	d.needDelegateSend = true
	if overwriteNote || d.jobLeadNote == "" {
		d.jobLeadNote = note
	}
}

func (d *toolRoundDisclosures) backgroundJobStarted(note string) {
	d.guideWants[0] = true
	d.needReadTranscript = true
	if d.jobLeadNote == "" {
		d.jobLeadNote = note
	}
}

func (d toolRoundDisclosures) hasSchemaTriggers() bool {
	return len(d.skillNames) > 0 || d.guideWants[0] || d.needReadTranscript || d.needDelegateSend
}

func (s *Session) classifyToolRoundDisclosures(calls []llm.ToolCallData, results []tool.ExecResult) toolRoundDisclosures {
	var out toolRoundDisclosures
	for i := range min(len(calls), len(results)) {
		res := results[i]
		if (res.Truncated && strings.Contains(res.Output, `read_transcript(transcript_ref="artifact:`)) ||
			strings.Contains(res.EphemeralPostFold, `read_transcript(transcript_ref="artifact:`) {
			out.guideWants[1] = true
			out.needReadTranscript = true
		}
		switch calls[i].Name {
		case "use_skill":
			if !res.IsError && !res.Rejected && !res.PrevalOnly && len(res.ToolState) > 0 {
				var st skillToolState
				if json.Unmarshal(res.ToolState, &st) == nil && st.Outcome.Identity.Name != "" {
					out.skillNames = append(out.skillNames, st.Outcome.Identity.Name)
				}
			}
		case "shell":
			var st struct {
				Mode      string `json:"mode"`
				JobID     string `json:"job_id"`
				TimedOut  bool   `json:"timed_out"`
				Truncated *bool  `json:"truncated"`
			}
			if len(res.ToolState) > 0 && json.Unmarshal(res.ToolState, &st) == nil && st.JobID != "" {
				if !res.IsError && (st.Mode == string(shelltool.Background) || st.TimedOut) {
					out.guideWants[0] = true
					if out.jobLeadNote == "" {
						out.jobLeadNote = "Background job started. Manage or inspect jobs directly:"
					}
				}
				isTruncated := st.Truncated != nil && *st.Truncated
				out.guideWants[1] = out.guideWants[1] || isTruncated
				if isTruncated || st.TimedOut || st.Mode != string(shelltool.Background) {
					out.needReadTranscript = true
				}
			}
		case "delegate":
			if !res.IsError && !res.Rejected && !res.PrevalOnly {
				var created struct {
					DelegateID string `json:"delegate_id"`
				}
				if json.Unmarshal([]byte(cmp.Or(res.FullOutput, res.Output)), &created) == nil && created.DelegateID != "" {
					out.delegateStarted("Delegate started. Manage or inspect delegates directly:", true)
				}
			}
		case "manage_worktree":
			out.guideWants[2] = out.guideWants[2] || (!res.Rejected && !res.PrevalOnly)
		case "run_code":
			if res.IsError && !res.Rejected && !res.PrevalOnly {
				out.guideWants[3] = true
			}
			if res.Truncated || strings.Contains(res.Output, "artifact:") || strings.Contains(res.FullOutput, "artifact:") {
				out.guideWants[1] = true
				out.needReadTranscript = true
			}
			if res.CodeCallEvidence != nil && !res.Rejected && !res.PrevalOnly {
				if len(res.CodeCallEvidence.AgentCalls) > 0 {
					out.needReadTranscript = true
					out.guideWants[4] = true
				}
				for _, tc := range res.CodeCallEvidence.ToolCalls {
					if !tc.OK {
						continue
					}
					switch tc.Tool {
					case "delegate":
						out.delegateStarted("Delegate started. Manage or inspect delegates directly:", false)
					case "shell":
						if tc.LaunchedHandle != "" {
							out.backgroundJobStarted("Background job started. Manage or inspect jobs directly:")
						}
					case "manage_worktree":
						out.guideWants[2] = true
					}
				}
			}
		}
	}
	out.guideWants[1] = out.guideWants[1] && s.canInstructTool("read_transcript")
	return out
}

// skillAlreadyDisclosedInLiveHistory reports whether name is already active in
// live context via a frozen preload, a live history carrier matching its
// recorded ordinary activation, or an in-flight delivery obligation. The
// history is hydrated for the carrier check: it reads skill content, which a
// stub drops.
func (s *Session) skillAlreadyDisclosedInLiveHistory(name string) bool {
	s.mu.Lock()
	entry := s.skills.Lifecycle().Inventory[name]
	if entry.Preload != nil {
		s.mu.Unlock()
		return true
	}
	var ordinary *schema.SkillContentIdentity
	if entry.Ordinary != nil {
		identity := entry.Ordinary.Identity
		ordinary = &identity
	}
	obligated := false
	for _, obligation := range s.skills.Lifecycle().Obligations {
		if obligation.Identity.Name == name {
			obligated = true
			break
		}
	}
	s.mu.Unlock()
	if obligated {
		return true
	}
	if ordinary == nil {
		return false
	}
	return skillstate.ContentInTurns(s.hydrateResidentTurns(func(schema.Turn) bool { return true }), *ordinary)
}

func (s *Session) pendingAutoDisclosedGuides(wants [5]bool) []string {
	anyWant := false
	for _, w := range wants {
		if w {
			anyWant = true
			break
		}
	}
	if !anyWant {
		return nil
	}
	s.mu.Lock()
	var candidates []string
	for i, name := range autoDisclosedGuideSkills {
		if wants[i] && s.isAutoDisclosedGuideLocked(name) {
			candidates = append(candidates, name)
		}
	}
	s.mu.Unlock()
	var names []string
	for _, name := range candidates {
		if !s.skillAlreadyDisclosedInLiveHistory(name) {
			names = append(names, name)
		}
	}
	return names
}

// maybeDiscloseGuidesForToolRound classifies post-tool-round outcomes once and
// applies both deferred-tool schema disclosures (independent of bundled guide
// availability) and any pending bundled guide skill activations.
func (s *Session) maybeDiscloseGuidesForToolRound(ctx context.Context, calls []llm.ToolCallData, results []tool.ExecResult) error {
	disclosures := s.classifyToolRoundDisclosures(calls, results)
	hasSchemas := disclosures.hasSchemaTriggers()
	if !hasSchemas && len(s.pendingAutoDisclosedGuides(disclosures.guideWants)) == 0 {
		return nil
	}
	var cancelErr error
	if abortErr := s.withResponseSideEffects(ctx, func() {
		if hasSchemas {
			s.steerToolRoundSchemaDisclosures(disclosures)
		}
		names := s.pendingAutoDisclosedGuides(disclosures.guideWants)
		if len(names) == 0 {
			return
		}
		opID, err := s.mintSkillOperationID()
		if err != nil {
			return
		}
		invocations := make([]skillstate.Invocation, 0, len(names))
		for _, name := range names {
			invocations = append(invocations, skillstate.Invocation{
				Name:          name,
				Route:         "auto_disclosure",
				InvocationID:  opID + ":" + name,
				AtomicGroupID: opID,
			})
		}
		batch, err := s.prepareSkillActivations(ctx, invocations)
		if err != nil {
			if ctx.Err() != nil {
				cancelErr = ctx.Err()
				return
			}
			s.emit(delivery.WarningDataFromError("auto-disclosing bundled guide skill failed", err))
			return
		}
		_ = s.admitSkillActivationBatch(batch)
	}); abortErr != nil {
		return abortErr
	}
	return cancelErr
}

func (s *Session) isAutoDisclosedGuideLocked(name string) bool {
	d, ok := s.skills.Catalog().Entries[name]
	if !ok || d.Unavailable || d.Controls.DisableModelInvocation {
		return false
	}
	return skill.IsAutoDisclosedGuideSkill(d) && s.skillAvailableToSession(name)
}

func (s *Session) filterEnvTrackerBundledGuidesLocked() {
	if s.envTracker == nil {
		return
	}
	s.envTracker.FilterRuntimeSkills(func(name string) bool {
		return !s.isAutoDisclosedGuideLocked(name)
	})
}
