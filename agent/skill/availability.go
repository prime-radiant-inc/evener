package skill

const (
	// GardeningMemorySkillName is the bundled skill whose instructions correct
	// memory pages with the memory save tools.
	GardeningMemorySkillName = "gardening-memory"
	// RunningJobsSkillName is the bundled guide for delegates, background shell
	// jobs, watches, and job inspection.
	RunningJobsSkillName = "running-jobs"
	// UsingWorktreesSkillName is the bundled guide for manage_worktree, local
	// merges, and post-merge worktree cleanup.
	UsingWorktreesSkillName = "using-worktrees"
	// ReadingTranscriptsSkillName is the bundled guide for read_transcript and
	// find_session_transcripts.
	ReadingTranscriptsSkillName = "reading-transcripts"
	// UsingCodeModeSkillName is the bundled guide for run_code workspace
	// execution, tools.*, artifacts.*, llm.*, and agents.*.
	UsingCodeModeSkillName = "using-code-mode"
	// WritingCodeWorkflowsSkillName is the bundled guide for composing
	// programmatic multi-step workflows and bounded convergence loops in run_code.
	WritingCodeWorkflowsSkillName = "writing-code-workflows"
	// BuildingJSWorkbenchesSkillName is the bundled guide for designing composable
	// fluent JS APIs and single-eval agent workbenches with Proxy diagnostics.
	BuildingJSWorkbenchesSkillName = "building-js-workbenches"
)

// SessionAvailability is the session capability a skill advertisement needs
// beyond the source's own controls. The owning Session computes it for a live
// catalog. For saved sessions the hub derives the HTML and memory flags
// from metadata and leaves the other capabilities unset.
type SessionAvailability struct {
	DisplayHTMLAvailable bool
	// MemorySaveAvailable reports that the session serves memory_write,
	// memory_edit and memory_delete.
	MemorySaveAvailable bool
	// RunningJobsAvailable reports that the session serves delegate, job_watch, or job_list.
	RunningJobsAvailable bool
	// WorktreeAvailable reports that the session serves the full manage_worktree tool.
	WorktreeAvailable bool
	// TranscriptsAvailable reports that the session serves read_transcript or find_session_transcripts.
	TranscriptsAvailable bool
	// CodeModeAvailable reports that the session serves run_code.
	CodeModeAvailable bool
}

// SkillAvailable reports whether a session with this availability may advertise
// and load name. Capability-gated bundled skills require their matching tools;
// every other skill is available as its source controls say.
func (a SessionAvailability) SkillAvailable(name string) bool {
	switch name {
	case "building-html-apps":
		return a.DisplayHTMLAvailable
	case GardeningMemorySkillName:
		return a.MemorySaveAvailable
	case RunningJobsSkillName:
		return a.RunningJobsAvailable
	case UsingWorktreesSkillName:
		return a.WorktreeAvailable
	case ReadingTranscriptsSkillName:
		return a.TranscriptsAvailable
	case UsingCodeModeSkillName, WritingCodeWorkflowsSkillName:
		return a.CodeModeAvailable
	default:
		return true
	}
}

// IsAutoDisclosedGuideSkill reports whether d is one of the bundled guide
// skills omitted from the Turn-1 <skill-catalog> and disclosed on first use.
// Non-bundled overrides (project, user, extra dirs) return false so they stay advertised.
func IsAutoDisclosedGuideSkill(d Descriptor) bool {
	if !d.Bundled {
		return false
	}
	switch d.CatalogName {
	case RunningJobsSkillName, UsingWorktreesSkillName, ReadingTranscriptsSkillName,
		UsingCodeModeSkillName, WritingCodeWorkflowsSkillName:
		return true
	default:
		return false
	}
}

// DescriptorAvailable reports whether a session with this availability may
// advertise and load d. Code Mode's bundled guides require CodeModeAvailable
// only when the winning descriptor is bundled, so project and user skills with
// those names retain their precedence in non-Code-Mode sessions.
func (a SessionAvailability) DescriptorAvailable(d Descriptor) bool {
	switch d.CatalogName {
	case UsingCodeModeSkillName, WritingCodeWorkflowsSkillName:
		if !d.Bundled {
			return true
		}
		return a.CodeModeAvailable
	default:
		return a.SkillAvailable(d.CatalogName)
	}
}

// UserEntriesForSession is UserEntries narrowed by a session's availability,
// preserving canonical order.
func (c Catalog) UserEntriesForSession(availability SessionAvailability) []Descriptor {
	entries := c.UserEntries()
	result := make([]Descriptor, 0, len(entries))
	for _, entry := range entries {
		if availability.DescriptorAvailable(entry) {
			result = append(result, entry)
		}
	}
	return result
}
