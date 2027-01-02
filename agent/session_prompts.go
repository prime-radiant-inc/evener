package agent

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"text/template"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/llm"
)

// ProjectDoc holds a single loaded project instruction file: its identifier
// path and raw content.
type ProjectDoc = workspace.InstructionDoc

// UserDocFile is the personal instructions file evener loads from the user
// config root ahead of every repo's own project docs.
const UserDocFile = "AGENTS.md"

// Serial lifecycle tests can override the per-command bound for a session
// snapshot without changing the defaults used by other workspace callers.
var gitExecTimeout = workspace.DefaultGitExecTimeout()

// snapshotEnvironmentInfo reads the environment snapshot used by this session.
// Tests can inject the host boundary while exercising the real lifecycle.
func (s *Session) snapshotEnvironmentInfo(env execenv.ExecutionEnvironment) schema.EnvironmentInfo {
	if snapshot := s.cfg.testOnly.environmentInfo; snapshot != nil {
		return snapshot(env, s.sclock())
	}
	return workspace.SnapshotEnvironment(env, s.sclock())
}

// systemPromptTemplateLabel names the embedded template in PROMPT_LOADED
// events.
const systemPromptTemplateLabel = "embedded:prompts/system.md.tmpl"

//go:embed prompts/system.md.tmpl
var systemPromptTemplateSource string

// systemPromptTemplate is parsed once, at package initialization: a template
// that does not parse fails every test in the package instead of failing a
// session at render time.
var systemPromptTemplate = template.Must(template.New("system.md.tmpl").Parse(systemPromptTemplateSource))

// executeSystemPromptTemplate renders the system prompt for data. It is a
// variable so a test can force a render failure.
var executeSystemPromptTemplate = func(data promptData) (string, error) {
	var buf bytes.Buffer
	if err := systemPromptTemplate.Execute(&buf, data); err != nil {
		return "", err
	}
	return strings.TrimSpace(collapseBlankLines(buf.String())), nil
}

// promptSource describes one input to the composed system prompt, reported in
// a PROMPT_LOADED event.
type promptSource struct {
	Label string
	Size  int
}

// collapseBlankLines reduces runs of 3+ consecutive newlines to 2
// (one blank line between sections).
func collapseBlankLines(s string) string {
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return s
}

var builtinAgentsCache struct {
	once   sync.Once
	agents map[string]plugin.Agent
	err    error
}

// BuiltinAgentNames returns the embedded role names in display order.
// Session-specific roles contributed by plugins are resolved separately.
func BuiltinAgentNames() ([]string, error) {
	roles, err := builtinAgents()
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(roles)), nil
}

// builtinAgents parses and returns the core agents embedded directly into the
// binary. These are keyed by their public name (no plugin prefix).
func builtinAgents() (map[string]plugin.Agent, error) {
	builtinAgentsCache.once.Do(func() {
		builtinAgentsCache.agents, builtinAgentsCache.err = loadBuiltinAgents()
	})
	if builtinAgentsCache.err != nil {
		return nil, builtinAgentsCache.err
	}
	return cloneBuiltinAgents(builtinAgentsCache.agents), nil
}

func loadBuiltinAgents() (map[string]plugin.Agent, error) {
	agentsFS := bundled.Agents()
	entries, err := fs.ReadDir(agentsFS, ".")
	if err != nil {
		return nil, fmt.Errorf("reading embedded agents dir: %w", err)
	}
	agents := make(map[string]plugin.Agent, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		data, err := fs.ReadFile(agentsFS, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("reading embedded agent %s: %w", entry.Name(), err)
		}
		agent, err := plugin.ParseAgent(data, "builtin")
		if err != nil {
			return nil, fmt.Errorf("parsing embedded agent %s: %w", entry.Name(), err)
		}
		agents[agent.Name] = agent
	}
	return agents, nil
}

func cloneBuiltinAgents(in map[string]plugin.Agent) map[string]plugin.Agent {
	out := make(map[string]plugin.Agent, len(in))
	for name, agent := range in {
		agent.Tools = append([]string(nil), agent.Tools...)
		agent.Skills = append([]string(nil), agent.Skills...)
		agent.Tasks = append([]task.TaskTemplate(nil), agent.Tasks...)
		out[name] = agent
	}
	return out
}

func renderResourceCapsJSON(cpus float64, memoryMB int64) string {
	if cpus <= 0 || math.IsNaN(cpus) || math.IsInf(cpus, 0) {
		cpus = 0
	}
	if memoryMB < 0 {
		memoryMB = 0
	}
	if cpus == 0 && memoryMB == 0 {
		return ""
	}
	caps := schema.ResourceCaps{
		CPUs:     cpus,
		MemoryMB: memoryMB,
	}
	payload, err := json.Marshal(caps)
	if err != nil {
		return ""
	}
	return string(payload)
}

func prependSystemPromptToUserMessage(systemPrompt string, user llm.Message) llm.Message {
	combined := user
	parts := make([]llm.ContentPart, 0, len(user.Content)+1)
	if systemPrompt != "" {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentText, Text: systemPrompt + "\n\n"})
	}
	parts = append(parts, user.Content...)
	combined.Content = parts
	return combined
}

const restoredSystemPromptLabel = "transcript:system_prompt" // PROMPT_LOADED source of a restored prompt

// prepareLaunchSystemPrompt applies the launch prompt selection rule a
// constructing session asks before initialization hooks: a valid restored
// prompt answers selection verbatim, so it suppresses the --system-prompt
// read; a missing or rejected prompt renders fresh and asks for the configured
// override. It returns the validated restored prompt ("" when the session must
// render fresh).
func (s *Session) prepareLaunchSystemPrompt(restoredPrompt string) (string, error) {
	// A failed render leaves prose in the cache, not a prompt, so the caller's
	// resolution over two saved fields can land on either one. Clearing it here
	// keeps installLaunchSystemPrompt's render the only way such a session gets
	// a prompt, and keeps the --system-prompt read asked for here.
	restoredPrompt = schema.ValidSavedSystemPrompt(restoredPrompt)
	if s.cfg.SystemPromptFile == "" || s.isSubagentSession() || restoredPrompt != "" {
		return restoredPrompt, nil
	}
	b, err := os.ReadFile(s.cfg.SystemPromptFile)
	if err != nil {
		return "", fmt.Errorf("reading system prompt override %s: %w", s.cfg.SystemPromptFile, err)
	}
	s.systemPromptOverride = string(b)
	return restoredPrompt, nil
}

// installLaunchSystemPrompt selects the system prompt a constructing session
// runs with: a validated restored prompt verbatim, or a fresh render from the
// current environment. It owns the launch failed-render policy (nothing frozen,
// meta records the fallback) and the PROMPT_LOADED provenance for whichever
// prompt is selected: restored prompts report their single saved source, and
// fresh renders report every input source renderSystemPrompt read.
func (s *Session) installLaunchSystemPrompt(env execenv.ExecutionEnvironment, restoredPrompt string) (warning string, renderFailed bool) {
	if restoredPrompt != "" {
		s.cachedSystemPrompt, s.systemPromptFrozen = restoredPrompt, true
		s.promptSourceLog = []promptSource{{Label: restoredSystemPromptLabel, Size: len(restoredPrompt)}}
		return "", false
	}
	// Load instruction docs only when rendering a fresh launch prompt.
	path := workspace.PersonalDocPath(s.cfg.AgentsDocPath, UserDocFile)
	docs, overflow := workspace.LoadInstructionDocs(s.currentEnv(), path, s.profile.ProjectDocFiles()...)
	s.projectDocs = docs
	if overflow != nil {
		s.projectDocsTruncated = true
		// A truncated doc silently drops the tail of the user's standing
		// instructions from the prompt. Buffer the diagnostic here and let
		// emitSessionStartEnvelope release it after SESSION_START (#1048).
		s.pendingInstructionWarnings = append(s.pendingInstructionWarnings, overflow.Warning(delivery.SanitizeWarningText))
	}
	warning, renderFailed = s.refreshSystemPromptCache(env)
	// Nothing was frozen, so the header this session writes carries no prompt
	// and meta is the only place a later successful render survives a restart.
	if renderFailed {
		s.persistFallbackPrompt = true
	}
	return warning, renderFailed
}

// rebuildPromptCache caches system prompt components that don't change between
// renders. env is the execution environment to render against: callers that
// already hold s.mu (e.g. SetModel) must pass s.env directly; callers that
// don't must resolve it via currentEnv() first — renderSystemPrompt
// cannot call currentEnv() itself since it is invoked from both locked and
// unlocked contexts and s.mu is not reentrant.
// It RETURNS the diagnostic for a failed render rather than emitting it, and
// that is a lock-safety requirement, not a style choice. Five of its six
// callers run under s.mu, and emit's first act is activeCausalProvenance(),
// which takes s.mu — so emitting from in here self-deadlocks a non-reentrant
// mutex with no concurrency involved at all.
//
// This RELOCATES the rule, it does not retire it. What the callee can no longer
// do, the caller now must: report only after unlocking (reportPromptRenderFailure),
// or buffer instead, which is what initSessionState does because nothing may
// reach the stream before SESSION_START. Each of the five locked call sites
// carries its own regression test, because moving the report back inside any one
// of those critical sections leaves the whole package green otherwise.
//
// The empty warning means nothing was omitted or failed; failed reports whether
// renderSystemPrompt returned its diagnostic text instead of a prompt.
func (s *Session) refreshSystemPromptCache(env execenv.ExecutionEnvironment) (warning string, failed bool) {
	// Turn 0 is immutable: changes arrive as appended diffs.
	if s.systemPromptFrozen {
		s.armEnvContext()
		return "", false
	}
	if s.cfg.testOnly.minimalSystemPrompt {
		s.cachedSystemPrompt = "test system prompt"
		s.promptSourceLog = nil
		s.systemPromptFrozen = true
		return "", false
	}
	prompt, warning, failed := s.renderSystemPrompt(env)
	// A failed render returns diagnostic prose, not a prompt. Keep the last
	// prompt that rendered so dependent work does not run on "Template rendering
	// failed: ..." text; only a session with no earlier prompt installs that
	// text, so the model is still told why it has none.
	if !failed || s.cachedSystemPrompt == "" {
		s.cachedSystemPrompt = prompt
	}
	s.systemPromptFrozen = !failed
	return warning, failed
}

// reportPromptRenderFailure emits the diagnostic refreshSystemPromptCache
// returned, if any. Callers MUST call it after releasing s.mu: it goes through
// emit, which takes s.mu to stamp provenance.
//
// It is a named function rather than an inline `if` at each site so the lock
// contract has somewhere to be written down once, and so a reader at a call
// site can see that the emit is deliberately outside the critical section
// above it rather than incidentally after it.
func (s *Session) reportPromptRenderFailure(warning string) {
	if warning == "" {
		return
	}
	s.emit(events.WarningData{Message: warning})
}

// commitTrailerPrompt returns the exact Co-authored-by line, or "" when
// provenance is off or cannot be built. It never invents a missing value.
func (s *Session) commitTrailerPrompt() string {
	mode, err := commitprovenance.Normalize(s.cfg.CommitProvenance)
	if err != nil || mode == commitprovenance.ModeOff {
		return ""
	}
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return ""
	}
	line, err := commitprovenance.Trailer(BuildVersion, s.profile.ID()+"/"+s.profile.Model(), host, s.ID())
	if err != nil {
		return ""
	}
	return line
}

// commitProvenanceWarning reports a provenance configuration value the session
// cannot honor. It is a pending session diagnostic, not a prompt-render
// failure: the prompt omits the section and the rest of the session proceeds.
func (s *Session) commitProvenanceWarning() string {
	mode, err := commitprovenance.Normalize(s.cfg.CommitProvenance)
	if err != nil {
		return err.Error()
	}
	if mode == commitprovenance.ModeOff {
		return ""
	}
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "commit provenance: host name unavailable"
	}
	if _, err := commitprovenance.Trailer(BuildVersion, s.profile.ID()+"/"+s.profile.Model(), host, s.ID()); err != nil {
		return err.Error()
	}
	return ""
}

// buildPromptData assembles a promptData from session state for
// template rendering, plus the PROMPT_LOADED sources for the inputs it read:
// the role and each append file. env is the ALREADY-RESOLVED execution
// environment (passed by renderSystemPrompt, which runs under a held
// s.mu): it must not be re-fetched via s.currentEnv(), which would re-lock the
// non-reentrant s.mu and deadlock.
func (s *Session) buildPromptData(env execenv.ExecutionEnvironment) (promptData, []promptSource) {
	agentName := s.cfg.AgentName
	if agentName == "" {
		agentName = defaultAgentName
	}
	var resourceCapsJSON string
	if resources := s.envInfo.Resources; resources != nil {
		resourceCapsJSON = renderResourceCapsJSON(resources.CPUs, resources.MemoryMB)
	}

	read := s.memoryContextEnabled()
	saves := s.memorySaveInstructionsEnabled()
	data := promptData{
		NonInteractive:           s.cfg.noOneToAsk(),
		BaseInstructionsOverride: strings.TrimSpace(s.systemPromptOverride),
		IsSubagent:               s.isSubagentSession(),
		ToolsOnlyChild:           s.cfg.ToolsOnlyChild,
		SuppliedWorktree:         s.cfg.spawn.ownWorktree,
		InteractiveEntityLinks:   s.isInteractiveRoot(),
		Surface:                  s.profile.Surface(),
		TurnEndsProcess:          s.cfg.TurnEndsProcess,
		DetachSupported:          shelltool.DetachSupported(env),
		MemoryRead:               read,
		MemorySearch:             read && s.canInstructTool("memory_search"),
		MemorySaves:              saves,
		ProjectMemory:            read && s.cfg.MemoryProjectID != "",
		WorkingDir:               s.envInfo.WorkingDir,
		IsGitRepo:                s.envInfo.IsGitRepo,
		GitBranch:                s.envInfo.GitBranch,
		Platform:                 s.envInfo.Platform,
		OSVersion:                s.envInfo.OSVersion,
		Today:                    s.envInfo.Today,
		Model:                    s.profile.Model(),
		KnowledgeCutoff:          s.envInfo.KnowledgeCutoff,
		ResourceCapsJSON:         resourceCapsJSON,
		Sandbox:                  sandboxPromptLine(env),
		Capabilities:             toolcatalog.CapabilityPreambleLines(toolcatalog.CapabilityFactsFromEnv(env, s.capabilities)),
		GitModifiedFiles:         s.envInfo.GitModifiedFiles,
		GitUntrackedFiles:        s.envInfo.GitUntrackedFiles,
		GitStatusUnknown:         s.envInfo.GitStatusUnknown,
		GitSnapshotFailed:        s.envInfo.GitSnapshotFailed,
		GitRecentCommitTitles:    s.envInfo.GitRecentCommitTitles,
		CommitTrailer:            s.commitTrailerPrompt(),
		WorkspaceTree:            s.envInfo.Workspace.Tree,
		BuildInfo:                s.envInfo.Workspace.BuildInfo,
		ResultToolName:           s.resultToolName(),
		UserInstructionOverride:  strings.TrimSpace(s.cfg.UserInstructionOverride),
		ProjectDocs:              s.projectDocs,
		IncludeProjectDocs:       s.includeProjectDocs(),
		ActivatedSkillBodies:     append([]string(nil), s.cfg.spawn.activatedSkillBodies...),
	}
	// The prompt names cwd separately. A tree rooted there can use the same
	// relative listing across worktrees without relabeling any other root.
	if entries, ok := strings.CutPrefix(data.WorkspaceTree, data.WorkingDir+"/\n"); ok && data.WorkingDir != "" {
		data.WorkspaceTree = "./\n" + entries
	}
	var sources []promptSource
	var roleSource *promptSource
	data.Role, roleSource = resolveRolePrompt(s.cfg.spawn.rolePromptOverride, agentName, bundled.Agents())
	if roleSource != nil {
		sources = append(sources, *roleSource)
	}

	// Skills. A skill this session cannot follow is left out, so the catalog
	// only offers usable skills.
	for _, descriptor := range s.skills.Catalog().ModelEntries() {
		if !s.skillAvailableToSession(descriptor.CatalogName) || skill.IsAutoDisclosedGuideSkill(descriptor) {
			continue
		}
		skillName, sm := descriptor.CatalogName, descriptor.Meta
		data.Skills = append(data.Skills, skillEntry{
			Name: sm.Name, CatalogName: skillName, Description: sm.Description,
			SkillFile: sm.SkillFile,
		})
	}

	// Profile tools (provider-visible wire form, matching what the API receives)
	profileDefs := s.profileWireToolDefs()
	// Use the same provider-visible tool definitions that are sent to the model.
	// Prompting with canonical names while the API receives mapped names such as
	// exec_command/grep_files/find_files is contradictory and confuses tool use.
	actualDefs := s.toolAdvert.Definitions()
	data.HasUseSkill = toolNameSetFromDefinitions(actualDefs)["use_skill"]
	data.CallableToolNames = toolNamesFromDefinitions(actualDefs)

	var nameMap map[string]string
	if s.profile != nil {
		nameMap = s.profile.ToolNameMap()
	}
	codeModeOnly := s.isCodeModeOnlySurfaceLocked()
	resultTool := s.resultToolName()

	// The section-facing tool-availability set: canonical names reachable
	// directly on the wire OR (in code_mode_only) via tools.* inside run_code.
	advertised := make(map[string]bool, len(actualDefs))
	for _, def := range actualDefs {
		advertised[toolcatalog.CanonicalName(def.Name, nameMap)] = true
	}
	callable := s.reg.RegisteredNames()
	if len(actualDefs) > 0 {
		for name := range callable {
			if advertised[name] {
				continue
			}
			if codeModeOnly && s.isToolReachableViaRunCodeLocked(name, resultTool) {
				continue
			}
			delete(callable, name)
		}
	}
	// Direct-call recipes need the one tool the direct interface admits:
	// CallableTools keeps run_code-bridge tools for their nested routes, so
	// the reader bullet gates its direct recipe on this flag and routes
	// through run_code otherwise.
	directReader := callable["read_transcript"] && (!codeModeOnly || advertised["read_transcript"])
	if codeModeOnly {
		data.UnavailableProfileToolNames = unavailableToolNamesWithCallable(profileDefs, actualDefs, callable, nameMap)
	} else {
		data.UnavailableProfileToolNames = unavailableToolNames(profileDefs, actualDefs)
	}

	// Delegation capability: a positive allowance unlocks the delegation
	// and background-jobs prompt surface only when those tools are callable.
	data.DelegationAllowance = s.delegationAllowance
	data.CanDelegate = s.canPromptDelegation()
	data.ManagerEnabled = s.hub.Enabled()
	data.ProjectManager = s.hub.Enabled() && s.cfg.ProjectManager
	data.ManagerDiscovery = s.hub.Enabled() && s.reg.Get("job_list") != nil
	data.ManagerStatus = s.hub.Enabled() && s.reg.Get("job_status") != nil
	data.WorktreeDisposeOnly = s.worktreeDisposeOnlySurface()
	data.CallableTools = callable
	data.DirectReader = directReader

	// ask_user's registration IS the interactive-root gate itself (spec §7
	// point 1); reading it back from the registry avoids a second predicate
	// that could drift from the real gate.
	data.HasAskUser = s.reg.Get("ask_user") != nil

	// Available subagent types
	data.AvailableAgents = s.availableAgentEntries()

	// CLI appends: each file is read once, and that read supplies both the
	// prompt text and its PROMPT_LOADED source. An unreadable file is skipped,
	// and its path is recorded so renderSystemPrompt can disclose the omission
	// instead of leaving the operator's instructions silently missing.
	for _, p := range s.cfg.SystemPromptAppend {
		b, err := os.ReadFile(p)
		if err != nil {
			data.unreadableAppends = append(data.unreadableAppends, p)
			continue
		}
		text := string(b)
		data.CLIAppends = append(data.CLIAppends, text)
		sources = append(sources, promptSource{Label: "append:" + p, Size: len(strings.TrimRight(text, "\n"))})
	}

	return data, sources
}

func (s *Session) isToolReachableViaRunCodeLocked(canonicalName, resultToolName string) bool {
	if s == nil || s.reg == nil {
		return false
	}
	regTool := s.reg.Get(canonicalName)
	if regTool == nil {
		return false
	}
	return !codemode.IsForbiddenTool(canonicalName, resultToolName)
}

// includeProjectDocs reports whether the system prompt renders the personal and
// repo instruction files. The docs load for every session, but the read-only
// explorer role omits them so its context stays small (#2579); every other
// session, working delegates included, obeys the same files its root does.
func (s *Session) includeProjectDocs() bool {
	return s.cfg.AgentName != "explorer"
}

func (s *Session) canPromptDelegation() bool {
	if s.delegationAllowance <= 0 || s.reg == nil {
		return false
	}
	for _, name := range delegationPromptToolNames {
		if s.reg.Get(name) == nil {
			return false
		}
	}
	return true
}

// sandboxPromptLine renders the workspace sandbox line for an env whose
// file tools are confined, so the model knows the immutable box it runs under —
// its mode and network when an OS sandbox enforces it, and which half is enforced
// when only the file tools do (see sandboxPromptBoundary). When a scratch
// directory has been provisioned, its path is appended (kata g8q6): a spawned
// shell command learns the scratch dir through $EVENER_SCRATCH_DIR, but
// the model's own file tools (write_file, read_file, …) never see process
// environment variables, so without this line a model has no way to discover the
// one directory its file tools can actually write to outside the worktree — it was
// observed guessing a literal "/tmp/...", which every sandboxed mode denies.
// Empty for an env whose file tools are unconfined, so the line is omitted
// entirely (byte-identical prompt to today). Takes the resolved env directly —
// the prompt-render path holds s.mu, so it must not re-fetch via s.currentEnv().
func sandboxPromptLine(env execenv.ExecutionEnvironment) string {
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return ""
	}
	apps := ""
	if le.AppsDir() != "" {
		apps = conversation.AppsPromptSegment + le.AppsDir()
	}
	if le.Sandbox == nil || !le.Sandbox.FileToolConfined() {
		return apps
	}
	line := sandboxPromptBoundary(le.Sandbox)
	if apps != "" {
		line += ". " + apps
	}
	if scratch := le.SessionScratchDir(); scratch != "" {
		tmpVar := "$" + envvars.TmpDir.Name
		line += ". Scratch directory (read-write even in this sandbox; also $" +
			envvars.EVENERScratchDir.Name + " for shell commands): " + scratch +
			". " + tmpVar + " is a separate directory, also writable, removed when the session ends"
		if le.Sandbox.Mode == sandbox.ModeReadOnly || le.Sandbox.WriteBlocked {
			if le.Sandbox.Enforced() {
				line += ". Read-only delegates may write only inside this scratch directory and " + tmpVar + "; all other writes are denied"
			} else {
				line += ". Your file tools may write only inside this scratch directory and " + tmpVar + "; all other file-tool writes are denied"
			}
		}
		line += ". Nothing in the scratch directory survives the end of session life; return what your parent needs in your result."
	}
	return line
}

// sandboxPromptBoundary states what the box actually holds. An enforced policy
// names its mode and network decision. A write-blocked policy with no OS sandbox
// — a read-only delegate on a host with no backend — must not name its mode:
// "off" would describe the ABSENT kernel box rather than the boundary the model
// actually runs under, and reporting it as an ordinary read-only sandbox would
// overstate. It says which half is enforced and which half is on the model's
// honour, because a degradation nobody discloses is how a delegate deleted its
// parent's deliverable.
func sandboxPromptBoundary(rp *sandbox.ResolvedPolicy) string {
	if !rp.Enforced() {
		boundary, _ := degradedReadOnlyBoundaryFor(rp.Mode, rp.WriteBlocked)
		return "read-only for your file tools — fixed for this session. This host has no sandbox backend, so the boundary is ENFORCED for your file tools (every file-tool write outside your scratch directory and $TMPDIR is denied) and ADVISORY for your shell: " + boundary.shellDisclosure("your shell") + ". Do not write outside the scratch directory and $TMPDIR. Your file tools will not traverse a symlinked directory either; if one is refused, name the real path instead of retrying"
	}
	netStr := "on"
	if !rp.Network {
		netStr = "off"
	}
	return fmt.Sprintf("%s (network %s) — fixed for this session", rp.Mode, netStr)
}

// renderSystemPrompt renders the system prompt from the embedded
// template. It returns the prompt, the diagnostic its caller must report, and
// whether the render failed (in which case the prompt is diagnostic text, not a
// prompt); see refreshSystemPromptCache for why the diagnostic is returned
// rather than emitted here, and for the env-locking contract.
func (s *Session) renderSystemPrompt(env execenv.ExecutionEnvironment) (string, string, bool) {
	data, inputSources := s.buildPromptData(env)
	result, err := executeSystemPromptTemplate(data)
	if err != nil {
		// The template parsed at package initialization, so an execution error
		// is a bug. Report it and hand the model a minimal prompt that says so.
		return schema.RenderFailureSystemPrompt(err),
			fmt.Sprintf("template render failed: %v", err), true
	}
	sources := make([]promptSource, 0, len(inputSources)+2)
	if data.BaseInstructionsOverride != "" {
		sources = append(sources, promptSource{Label: "cli:" + s.cfg.SystemPromptFile, Size: len(data.BaseInstructionsOverride)})
	}
	sources = append(sources, promptSource{Label: systemPromptTemplateLabel, Size: len(result)})
	sources = append(sources, inputSources...)
	s.promptSourceLog = sources
	return result, unreadableAppendWarning(data.unreadableAppends), false
}

// unreadableAppendWarning discloses SystemPromptAppend files that could not be
// read and were therefore left out of the rendered prompt. The contract on
// SystemPromptAppend says its contents are always applied, so a skip that is
// not disclosed is a silent loss of operator-supplied instructions (CORE-08).
func unreadableAppendWarning(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return "system prompt append file(s) could not be read and were skipped: " + strings.Join(paths, ", ")
}
