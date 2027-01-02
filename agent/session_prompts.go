package agent

import (
	"bytes"
	"cmp"
	"context"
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
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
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

// promptData is the template context for system prompt rendering.
// Assembled from session state; not a source of truth.
type promptData struct {
	// Resolution context
	NonInteractive           bool
	BaseInstructionsOverride string
	// IsSubagent is true for a delegate session (isSubagentSession: a live
	// spawn, or a session whose persisted meta marks it a subagent, never a
	// forked root): delegates get their own delegation guidance and none of
	// the root-only sections.
	IsSubagent bool
	// ToolsOnlyChild identifies a hosted ACP child with a per-prompt deadline.
	ToolsOnlyChild bool
	// SuppliedWorktree marks a delegate working in a worktree of its own.
	SuppliedWorktree bool
	// InteractiveEntityLinks is true for an interactive human-partner root
	// session (isInteractiveRoot); one-shot/headless sessions (including
	// --ask-responder) and subagents never receive this guidance.
	InteractiveEntityLinks bool
	// Surface is the provider surface the session's profile speaks
	// ("openai", "anthropic", ...), for surface-specific guidance.
	Surface string
	// Role is the resolved role body: the role prompt override, or the bundled
	// agent definition's body without its frontmatter.
	Role string
	// TurnEndsProcess is true in a one-shot run (`evener run`, and every
	// delegate under it): the process exits once the turn's work drains, so a
	// background shell job still running then is stopped instead of waking the
	// session later.
	TurnEndsProcess bool
	// DetachSupported gates the Background work detach guidance, like the shell
	// schema's mode: a wrapper-backed environment refuses DetachCommand
	// (#4922), so the prompt must not send the model to detached.
	DetachSupported bool
	// MemoryRead gates the memory guidance section: memory is enabled, bound,
	// and memory_read is callable. MemorySearch additionally requires
	// memory_search.
	MemoryRead   bool
	MemorySearch bool
	// MemorySaves is true when the session may be told to save memory (the
	// memory save tools are callable).
	MemorySaves bool
	// ProjectMemory is true when memory is readable and a project id is set.
	ProjectMemory bool

	// Environment
	WorkingDir      string
	IsGitRepo       bool
	GitBranch       string
	Platform        string
	OSVersion       string
	Today           string
	Model           string // from profile, not EnvironmentInfo
	KnowledgeCutoff string
	// ResourceCapsJSON carries the shared host limits from the trusted environment
	// snapshot. The launch prompt omits this block when the limits are unknown.
	ResourceCapsJSON string
	// Sandbox is the pre-rendered workspace sandbox line for a sandboxed
	// session ("<mode> (network on|off) — fixed for this session", plus the
	// scratch directory path when one has been provisioned); empty when the
	// session is unsandboxed, so the line is omitted (byte-identical to today).
	Sandbox string
	// Capabilities are the capability-preamble lines that follow the sandbox
	// line: writable roots, masked-path count, PATH source, scratch vars, cache
	// facts, and the session-start toolchain probe. Every line states a resolved
	// policy fact or a measurement; an unrunnable probe renders "unprobed". An
	// unsandboxed session gets this same block without the sandbox-derived lines
	// (toolcatalog.CapabilityPreambleLines).
	Capabilities []string

	// Git
	GitModifiedFiles  int
	GitUntrackedFiles int
	// GitStatusUnknown is true when the session-start status read was truncated
	// or failed, so the two counts above are not a claim about the working tree;
	// the template omits them rather than render a clean-repo number.
	GitStatusUnknown bool
	// GitSnapshotFailed is true when a git probe could not run or was cut short,
	// so the repository fields are incomplete. The template must not turn that
	// into "Not a git repository." — that is a positive claim empty data cannot
	// support (#4517).
	GitSnapshotFailed     bool
	GitRecentCommitTitles []string
	// CommitTrailer is the exact Co-authored-by line the model is told to end
	// commit messages with. Empty when provenance is off or cannot be built.
	CommitTrailer string

	// Workspace
	WorkspaceTree string
	BuildInfo     string

	// Skills
	Skills               []skillEntry
	HasUseSkill          bool
	ActivatedSkillBodies []string

	// Tool availability for the current role/session
	CallableToolNames           []string
	UnavailableProfileToolNames []string

	// CallableTools is the set of canonical tool names this session's registry
	// actually serves. Sections ask it through HasTool so a canned instruction
	// never names a tool the session cannot call (ruled 2026-08-06) — the
	// prompt-side twin of Session.canInstructTool.
	CallableTools map[string]bool

	// DirectReader reports whether the session's direct tool interface
	// admits read_transcript as a plain tool call. The shell bullet words its
	// reader recipe as a direct call only under this and routes through
	// run_code in the HasTool-only branch: on the code_mode_only surface
	// CallableTools keeps run_code-bridge tools whose plain calls the
	// interface rejects.
	DirectReader bool

	// HasAskUser gates the ask-user prompt section (spec §4.5): true exactly
	// when ask_user is registered, i.e. an interactive root session (spec §7).
	HasAskUser bool

	// Delegation capability (spec §1, §5): CanDelegate is true when this session
	// has a positive allowance and the delegation tools are actually
	// callable. Drives the subagent template's conditional delegation/background-
	// jobs sections and the stated allowance.
	CanDelegate         bool
	DelegationAllowance int
	ManagerEnabled      bool
	ProjectManager      bool
	ManagerDiscovery    bool
	ManagerStatus       bool
	WorktreeDisposeOnly bool

	// Available agents (for delegate)
	AvailableAgents []agentEntry

	// Project docs
	ProjectDocs []ProjectDoc
	// IncludeProjectDocs gates the ProjectDocs block; the explorer role alone
	// leaves it out (#2579). See includeProjectDocs for the full rule.
	IncludeProjectDocs bool

	// Result tool
	ResultToolName string // "communicate" or override

	// User instruction override (highest priority, appended last)
	UserInstructionOverride string

	// CLI appends (--system-prompt-append, applied after everything)
	CLIAppends []string

	// unreadableAppends lists SystemPromptAppend paths whose read failed, so
	// renderSystemPrompt can disclose that the requested file was left out. It is not a template input.
	unreadableAppends []string
}

// skillEntry is a skill for template rendering.
type skillEntry struct {
	Name        string
	CatalogName string // name shown in the system prompt skill catalog
	Description string
	SkillFile   string // SKILL.md path (for read_file profiles)
}

func (s skillEntry) CatalogNameOrName() string {
	if strings.TrimSpace(s.CatalogName) != "" {
		return s.CatalogName
	}
	return s.Name
}

// agentTaskEntry is a summarized default task in a spawnable agent workflow.
type agentTaskEntry struct {
	Title                 string
	Description           string
	ReplacedByParentTasks bool
}

// agentEntry is a spawnable agent for template rendering: what the role is for
// and which tasks it starts with.
//
// It carries no tool list on purpose. The launch prompt is immutable (#6959),
// so a per-role capability list rendered into it describes launch time forever;
// a config edit that makes a tool reachable would then leave the prompt and the
// delegate schema advertising different capabilities on one request. The
// delegate tool's agent_type description is rebuilt per request and is the
// single source for current per-role tools.
type agentEntry struct {
	Name        string
	Description string
	TaskList    []agentTaskEntry
}

// ConciseDescription returns the normalized first sentence of Description (up to
// 160 bytes) so the Turn-1 <available_agents> roster fits one crisp line per role.
func (a agentEntry) ConciseDescription() string {
	return boundedFirstSentence(a.Description, "", 160)
}

func boundedFirstSentence(s, empty string, maxBytes int) string {
	text := strings.Join(strings.Fields(s), " ")
	if text == "" {
		return empty
	}
	for i := 0; i < len(text); i++ {
		if (text[i] == '.' || text[i] == '!' || text[i] == '?') && (i+1 == len(text) || text[i+1] == ' ') {
			text = text[:i+1]
			break
		}
	}
	if len(text) > maxBytes {
		return strings.TrimSpace(runetrim.Cut(text, maxBytes-3)) + "..."
	}
	return text
}

func toolNamesFromDefinitions(defs []llm.ToolDefinition) []string {
	names := make([]string, 0, len(defs))
	seen := make(map[string]bool, len(defs))
	for _, td := range defs {
		if td.Name == "" || seen[td.Name] {
			continue
		}
		seen[td.Name] = true
		names = append(names, td.Name)
	}
	return names
}

func toolNameSetFromDefinitions(defs []llm.ToolDefinition) map[string]bool {
	names := make(map[string]bool, len(defs))
	for _, td := range defs {
		if td.Name == "" {
			continue
		}
		names[td.Name] = true
	}
	return names
}

func unavailableToolNames(profileDefs, actualDefs []llm.ToolDefinition) []string {
	actual := toolNameSetFromDefinitions(actualDefs)
	missing := make([]string, 0)
	for _, td := range profileDefs {
		if td.Name == "" || actual[td.Name] {
			continue
		}
		missing = append(missing, td.Name)
	}
	return missing
}

func unavailableToolNamesWithCallable(profileDefs, actualDefs []llm.ToolDefinition, callable map[string]bool, nameMap map[string]string) []string {
	actual := toolNameSetFromDefinitions(actualDefs)
	missing := make([]string, 0)
	for _, td := range profileDefs {
		if td.Name == "" || actual[td.Name] {
			continue
		}
		if callable[toolcatalog.CanonicalName(td.Name, nameMap)] {
			continue
		}
		missing = append(missing, td.Name)
	}
	return missing
}

func summarizeTaskPrompt(prompt string) string {
	return boundedFirstSentence(prompt, "(no description)", 120)
}

func agentTaskEntries(tasks []task.TaskTemplate) []agentTaskEntry {
	entries := make([]agentTaskEntry, 0, len(tasks))
	for _, task := range tasks {
		entries = append(entries, agentTaskEntry{
			Title:                 task.Title,
			Description:           summarizeTaskPrompt(task.Prompt),
			ReplacedByParentTasks: task.Insert == "parent_tasks",
		})
	}
	return entries
}

// HasTool reports whether the session can actually call the named tool, by its
// canonical name. Prompt sections call it — `{{ if .HasTool "read_transcript" }}`
// — so instruction text is written only for tools the session has; a typed
// agent's tools: allowlist deletes the rest, and a page of instructions for
// deleted tools is a page the model can only fail.
func (d promptData) HasTool(name string) bool {
	return d.CallableTools[name]
}

// resolveRolePrompt returns the role body and its PROMPT_LOADED source: the
// role prompt override when one is set, otherwise the bundled agent
// definition's body with its frontmatter stripped. A bundled definition
// reports its source even when its body is empty; an agent with no
// definition, or one that does not parse, has no role and no source.
func resolveRolePrompt(override, agentName string, agents fs.FS) (string, *promptSource) {
	if body := strings.TrimSpace(override); body != "" {
		return body, &promptSource{Label: "config:role_prompt_override", Size: len(body)}
	}
	raw, err := fs.ReadFile(agents, agentName+".md")
	if err != nil {
		return "", nil
	}
	doc, err := frontmatter.Parse(string(raw))
	if err != nil {
		return "", nil
	}
	body := strings.TrimSpace(doc.Body)
	return body, &promptSource{Label: "agent:" + agentName, Size: len(body)}
}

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
