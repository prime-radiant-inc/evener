package tool

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// MemoryIndexGenerated is the refusal of a write, edit or delete of MEMORY.md
// at a memory scope's root, which Evener generates from the pages.
const MemoryIndexGenerated = "MEMORY.md is generated from each page's frontmatter; edit a page's when line or tags instead"

// MemoryDefinition preserves the ordinary tool schema and adds trusted-scope
// selection. Its path parameter is described as relative to the scope root,
// since the ordinary tool's description invites a workspace or absolute path.
func MemoryDefinition(base llm.ToolDefinition, name string) llm.ToolDefinition {
	base.Name = name
	base.Parameters = CloneSchemaMap(base.Parameters)
	props := base.Parameters["properties"].(map[string]any)
	props["scope"] = map[string]any{"type": "string", "enum": []any{"personal", "project"}, "description": "Memory scope."}
	if param, ok := props["file_path"].(map[string]any); ok {
		param["description"] = "Memory path relative to scope root (e.g. topic.md)."
	}
	if param, ok := props["path"].(map[string]any); ok {
		param["description"] = "Relative path to search (blank = whole scope)."
	}
	base.Parameters["required"] = append(base.Parameters["required"].([]string), "scope")
	if name == "memory_read" && !strings.Contains(base.Description, "Reading MEMORY.md") {
		base.Description += " Reading MEMORY.md at the scope root returns the whole generated index."
	}
	if name == "memory_search" {
		if param, ok := props["pattern"].(map[string]any); ok {
			param["description"] = "RE2 regex; plain words match literally."
		}
	}
	base.Description = "Memory wiki (`personal`/`project` relative path). " + base.Description
	return base
}

func DefMemoryRead() llm.ToolDefinition {
	return MemoryDefinition(DefReadFile(), "memory_read")
}

func DefMemoryDelete() llm.ToolDefinition {
	return MemoryDefinition(llm.ToolDefinition{
		Description: "Remove a memory file; read first and update cross-links separately.",
		Parameters: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
			"required":   []string{"file_path"},
		},
	}, "memory_delete")
}

// DefMemoryWrite is memory_write: the page's when line and body. Evener writes
// the frontmatter from when.
func DefMemoryWrite() llm.ToolDefinition {
	return MemoryDefinition(llm.ToolDefinition{
		Description: "Write or replace one memory page; Evener generates frontmatter from `when`.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"file_path": map[string]any{"type": "string"},
				"when":      map[string]any{"type": "string", "description": "When a future session needs this fact."},
				"content":   map[string]any{"type": "string", "description": "Heading, single fact, **Why:**, and **How to apply:** (no frontmatter)."},
			},
			"required": []string{"file_path", "when", "content"},
		},
	}, "memory_write")
}

// readFileCoreDescription is the description every read_file vision regime
// shares. A regime appends its own vision_prompt sentence, or none when the
// model sees images and PDFs inline.
const readFileCoreDescription = "Read numbered text, image, or PDF."

// defReadFile builds read_file's shared schema so the three vision regimes and
// memory_read cannot drift on the core description, offset, limit, or pages.
// visionSuffix is appended to the description, and visionParamDesc becomes the
// vision_prompt property; both are empty in Regime 1, which omits vision_prompt
// entirely (#6190).
func defReadFile(visionSuffix, visionParamDesc string) llm.ToolDefinition {
	props := map[string]any{
		"file_path": map[string]any{"type": "string", "description": "Path."},
		"offset":    map[string]any{"type": "integer", "description": "1-based start line (default 1), or negative from EOF."},
		"limit":     map[string]any{"type": "integer", "description": "Max lines (default 2000, ~48 KB cap; 1 reads one long line uncut; omit with negative offset to keep EOF)."},
		"pages":     map[string]any{"type": "string", "description": "PDF pages (e.g. \"1-5\", max 20; required >10 pages/20 MiB)."},
	}
	if visionParamDesc != "" {
		props["vision_prompt"] = map[string]any{"type": "string", "description": visionParamDesc}
	}
	return llm.ToolDefinition{
		Name:        "read_file",
		Description: readFileCoreDescription + visionSuffix,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           props,
			"required":             []string{"file_path"},
		},
	}
}

// DefToolSearch defines the compact read-only discovery tool that loads full
// parameter schemas for deferred tools without mutating req.Tools.
func DefToolSearch() llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name:        "tool_search",
		Description: "Load deferred tool schemas by exact `names` or keyword `query`.",
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"names": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Deferred tool names.",
				},
				"query": map[string]any{
					"type":        "string",
					"description": "Keyword filter (\"all\" or empty lists all).",
				},
			},
		},
	}
}

// DefReadFile returns read_file for Regime 3, where images and PDFs both use
// the vision side-channel.
func DefReadFile() llm.ToolDefinition {
	return defReadFile(" Pass `vision_prompt` for images/PDFs.", "Image/PDF OCR or visual query.")
}

// DefReadFileNativeVision returns read_file tailored for Regime 1: neither images
// nor PDFs run the side-channel. vision_prompt is omitted from advertised
// properties and the description omits the vision_prompt sentence (#6190).
func DefReadFileNativeVision() llm.ToolDefinition {
	return defReadFile("", "")
}

// DefReadFilePDFVisionOnly returns read_file tailored for Regime 2: images are
// native inline, while PDFs use the side-channel. vision_prompt is kept and
// scoped to PDF files in both the tool description and parameter description (#6190).
func DefReadFilePDFVisionOnly() llm.ToolDefinition {
	return defReadFile(" Pass `vision_prompt` for PDFs.", "PDF OCR or visual query.")
}

func DefWriteFile() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "write_file",
		Description: "Create or overwrite a file and its parent dirs.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"file_path": map[string]any{"type": "string", "description": "Path."},
				"content":   map[string]any{"type": "string", "description": "Content."},
			},
			"required": []string{"file_path", "content"},
		},
	}
}

func DefListDir() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "list_dir",
		Description: "List directory entries with type suffixes ('/', '@', '*').",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "Dir (default root)."},
				"depth":  map[string]any{"type": "integer", "default": 1, "description": "Depth (1-16)."},
				"offset": map[string]any{"type": "integer", "default": 0, "description": "Start offset."},
				"limit":  map[string]any{"type": "integer", "default": 1000, "description": "Max entries."},
			},
		},
	}
}

func defEditFile(readTool, writeTool string) llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "edit_file",
		Description: fmt.Sprintf(
			"Apply disjoint replacements atomically against the original file (read with %s first, omit line prefixes, merge nearby/overlapping edits; rewrite with %s).",
			readTool, writeTool,
		),
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"file_path": map[string]any{
					"type":        "string",
					"description": "File path.",
				},
				"edits": map[string]any{
					"type":        "array",
					"minItems":    1,
					"description": "Disjoint replacements to apply.",
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"old_string": map[string]any{
								"type":        "string",
								"description": "Exact text from original file (unique unless `replace_all` is true).",
							},
							"new_string": map[string]any{
								"type":        "string",
								"description": "Replacement text.",
							},
							"replace_all": map[string]any{
								"type":        "boolean",
								"default":     false,
								"description": "Replace all matches.",
							},
						},
						"required": []string{"old_string", "new_string"},
					},
				},
			},
			"required": []string{"file_path", "edits"},
		},
	}
}

func DefEditFile() llm.ToolDefinition {
	return defEditFile("read_file", "write_file")
}

func DefMemoryEdit() llm.ToolDefinition {
	return MemoryDefinition(defEditFile("memory_read", "memory_write"), "memory_edit")
}

// DefShell is the fully capable seed form, equivalent to
// DefShellWithDetach(true). Sessions narrow it for their live environment.
func DefShell() llm.ToolDefinition {
	return DefShellWithDetach(true, true)
}

// ShellModeProperty returns the shell schema's mode property for an
// environment whose execenv.DetachSupportReporter reports detachAvailable. When
// false, the enum and description omit "detached" so the advertised modes match
// what DetachCommand accepts.
func ShellModeProperty(detachAvailable bool) map[string]any {
	modeEnum := []any{"foreground", "background"}
	modeDescription := "foreground: builds, tests, and waited commands (auto-backgrounds at 2m); background: only for independent parallel work or a session-owned service that must return immediately (stops on exit)"
	if detachAvailable {
		modeEnum = append(modeEnum, "detached")
		modeDescription += "; detached: outlives exit, returns PID only, no job/notice, discards unredirected output (pass abs paths and redirect logs)."
	} else {
		modeDescription += "."
	}
	return map[string]any{
		"type":        "string",
		"enum":        modeEnum,
		"default":     "foreground",
		"description": modeDescription,
	}
}

// DefShellWithDetach returns the shell definition for an environment whose
// execenv.DetachSupportReporter reports detachAvailable, worded for whether
// the session serves read_transcript.
func DefShellWithDetach(detachAvailable, canReadTranscript bool) llm.ToolDefinition {
	// The retained-output recipe names a tool, and the steering-tool-gate
	// ruling forbids prescribing one the session cannot call: a session
	// without read_transcript gets the retention fact without the recipe.
	retention := "retaining the output on disk"
	if canReadTranscript {
		retention = "retaining the output on disk for `read_transcript(transcript_ref=\"job:<job_id>\", output_match=...)`"
	}
	return defShell(detachAvailable, retention)
}

// DefShellNestedReader is the shell description the run_code catalog serves:
// the registry seed's recipe names the direct read_transcript call a cell
// cannot make, so the catalog words the bridge route instead.
// readerInCatalog=false keeps the bare retention fact for a session with no
// reader at all.
func DefShellNestedReader(detachAvailable, readerInCatalog bool) llm.ToolDefinition {
	retention := "retaining the output on disk"
	if readerInCatalog {
		retention = "retaining the output on disk for `tools.read_transcript({transcript_ref, output_match})`"
	}
	return defShell(detachAvailable, retention)
}

func defShell(detachAvailable bool, retention string) llm.ToolDefinition {
	modeHint := "`background`"
	if detachAvailable {
		modeHint = "`background`/`detached`"
	}
	return llm.ToolDefinition{
		Name:        "shell",
		Description: "Run Bash (pipefail). Large/background runs return a bounded digest + `job_id` (" + retention + ") and notify on exit; run commands bare—piping through `head`/`tail` destroys the retained transcript without saving context. Use " + modeHint + ", not `&`.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"command":     map[string]any{"type": "string", "description": "Command."},
				"description": map[string]any{"type": "string", "description": "Summary."},
				"mode":        ShellModeProperty(detachAvailable),
				"cwd":         map[string]any{"type": "string", "description": "Dir."},
			},
			"required": []string{"command"},
		},
	}
}

// DelegateSandboxSchema describes the sandbox control that the current
// session can actually enforce. Available=false removes the sandbox knob;
// an explicit value is still rejected by the handler rather than ignored.
// Modes lists the mode names the parent floor permits (informational);
// SandboxEnum (or, when empty, DelegateSandboxEnumFromModes over Modes)
// becomes the sandbox property's enum: combined mode+network values such
// as "read-only+nonet" and "nonet".
type DelegateSandboxSchema struct {
	Available bool
	Modes     []string
	// SandboxEnum carries the precomputed combined sandbox+sandbox_net enum
	// values (e.g. "off", "read-only", "read-only+nonet", "nonet"). Empty
	// derives the enum from Modes via DelegateSandboxEnumFromModes.
	SandboxEnum []string
	// ModelDescription is appended to the model override description when a
	// caller has captured a bounded, startup-frozen availability snapshot.
	// Empty preserves the generic string contract.
	ModelDescription string
}

const delegateModelOverrideDescription = "Model override (default: current)."

// shortTaskTitleDescription is the shared "<10 words" contract for a task
// item's short title, used by both task surfaces: the delegate brief's
// seeded task_list items (field `title`) and the task_list tool's add items
// (field `description`).
const shortTaskTitleDescription = "Title (<10 words)."

// DelegateModelDescriptionAdditionBudget reports how many bytes may be
// appended to the model parameter's fixed description without exceeding the
// caller's total schema-description budget.
func DelegateModelDescriptionAdditionBudget(maxBytes int) int {
	budget := maxBytes - len([]byte(delegateModelOverrideDescription)) - 1
	if budget < 0 {
		return 0
	}
	return budget
}

// delegateReasoningEffortLevels is the portable effort vocabulary the delegate
// tool advertises and its handler accepts: the session's canonical levels plus
// the explicit off sentinel. Deriving it from llm keeps the tool schema from
// being narrower than createDelegate's validation, which rejected a legitimate
// level at argument validation before the handler ever saw it.
func delegateReasoningEffortLevels() []string {
	return llm.AcceptedReasoningEfforts()
}

// delegateReasoningEffortDescription explains the non-enum semantics of
// reasoning_effort; the enum itself carries the accepted values.
func delegateReasoningEffortDescription() string {
	return fmt.Sprintf("Effort (%#q=off; default inherits).", llm.ReasoningEffortNone)
}

// DefDelegate returns the default delegate tool definition with free-form
// agent_type and the full sandbox surface. Session callers use
// DefDelegateWithSandbox so advertised roles and sandbox controls match the
// live session.
func DefDelegate() llm.ToolDefinition {
	return DefDelegateWithSandbox(nil, DelegateSandboxSchema{
		Available: true,
		Modes:     []string{"off", "read-only", "workspace-write", "restricted"},
	})
}

// DelegateRoleWriteNote notes that the explorer role is read-only (no edit
// tools), shared between the static delegate schema and the live per-role
// capability roster appended at request time.
const DelegateRoleWriteNote = "explorer is read-only."

// DefDelegateWithSandbox defines the delegate tool, which starts a NEW
// delegate conversation and returns its durable stable identity. agentTypes
// constrains the agent_type enum to the session's available roles; nil omits
// the enum (free-form). sandboxSchema exposes only the sandbox controls and
// model descriptions the session can enforce. reasoning_effort uses the
// delegate contract's portable vocabulary (delegateReasoningEffortLevels); the
// handler clamps it to the child model's own ladder.
func DefDelegateWithSandbox(agentTypes []string, sandboxSchema DelegateSandboxSchema) llm.ToolDefinition {
	strictFalse := false
	effortLevels := delegateReasoningEffortLevels()
	agentTypeSchema := map[string]any{
		"type":        "string",
		"description": "Role. " + DelegateRoleWriteNote,
	}
	if len(agentTypes) > 0 {
		agentTypeSchema["enum"] = append([]string(nil), agentTypes...)
	}
	def := llm.ToolDefinition{
		Name: "delegate",
		Description: "Start a delegate (`delegate_id`; follow up: `delegate_send(to=<delegate_id>)`). " +
			"`watch_parent=true` allows it to observe you.",
		Strict: &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"prompt": map[string]any{
					"type":        "string",
					"description": "Self-contained brief: goal, facts, owned paths, check, evidence.",
				},
				"task_list": map[string]any{
					"type":        "array",
					"description": "Ordered steps.",
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"title":            map[string]any{"type": "string", "description": shortTaskTitleDescription},
							"prompt":           map[string]any{"type": "string", "description": "Step."},
							"reasoning_effort": map[string]any{"type": "string", "enum": append(slices.Clone(effortLevels), "inherit"), "default": "inherit", "description": "Effort."},
							"type":             map[string]any{"type": "string", "enum": []string{"research", "implement", "verify", "fix"}, "default": "implement", "description": "Kind."},
						},
						"required": []string{"title", "prompt"},
					},
				},
				"agent_type":           agentTypeSchema,
				"model":                map[string]any{"type": "string", "description": delegateModelOverrideDescription},
				"reasoning_effort":     map[string]any{"type": "string", "description": delegateReasoningEffortDescription(), "enum": effortLevels},
				"delegation_allowance": map[string]any{"type": "integer", "description": "Child delegation cap (0=leaf; < yours; default yours-1)."},
				"watch_parent":         map[string]any{"type": "boolean", "description": "Allow it to observe you."},
				"fork_context": map[string]any{
					"type": "boolean", "default": false,
					"description": "Copy your history (same model/provider).",
				},
				"isolation": map[string]any{
					"type":        "string",
					"enum":        []string{"worktree"},
					"description": "Own git worktree, for delegates that write files.",
				},
				"name": map[string]any{
					"type":        "string",
					"description": "Label/worktree branch (new git ref).",
				},
				"sandbox": map[string]any{
					"type":        "string",
					"enum":        []string{"off", "read-only", "workspace-write", "restricted"},
					"description": "Sandbox (at least as confining): off, read-only (no writes), workspace-write (working tree writes), restricted (working tree only), +nonet, nonet.",
				},
				"result_schema": map[string]any{
					"type":                 "object",
					"description":          "JSON Schema on initial/resumed turns (structured_result, structured_result_reason).",
					"additionalProperties": true,
				},
			},
			"required": []string{"prompt"},
		},
	}
	props := def.Parameters["properties"].(map[string]any)
	if sandboxSchema.ModelDescription != "" {
		props["model"].(map[string]any)["description"] = strings.TrimSpace(props["model"].(map[string]any)["description"].(string) + " " + sandboxSchema.ModelDescription)
	}
	if !sandboxSchema.Available {
		delete(props, "sandbox")
		return def
	}
	if len(sandboxSchema.SandboxEnum) > 0 {
		props["sandbox"].(map[string]any)["enum"] = append([]string(nil), sandboxSchema.SandboxEnum...)
	} else if enum := DelegateSandboxEnumFromModes(sandboxSchema.Modes, true, false); len(enum) > 0 {
		props["sandbox"].(map[string]any)["enum"] = enum
	} else {
		// No usable sandbox mode; remove the control entirely.
		delete(props, "sandbox")
	}
	return def
}

// DelegateSandboxEnumFromModes expands sandbox mode names into the combined
// sandbox+sandbox_net enum values: each non-off mode produces a base value
// (inherit parent network) and a +nonet variant (disable network). When the
// parent network is off, only +nonet variants are emitted. Bare "nonet"
// (inherit the parent's mode, disable network) is available under any non-off
// parent with network on; when parentModeOff it is omitted, since network
// confinement is meaningless without a sandbox.
func DelegateSandboxEnumFromModes(modes []string, parentNetwork, parentModeOff bool) []string {
	var values []string
	for _, mode := range modes {
		if mode == "off" {
			values = append(values, "off")
			continue
		}
		if parentNetwork {
			// Parent has network: base value inherits network, +nonet disables it.
			values = append(values, mode, mode+"+nonet")
		} else {
			// Parent network is off: only +nonet is enforceable.
			values = append(values, mode+"+nonet")
		}
	}
	if parentNetwork && !parentModeOff {
		values = append(values, "nonet")
	}
	return values
}

// DefDelegateSend defines the delegate_send tool, the single follow-up surface
// for your own durable delegates.
func DefDelegateSend() llm.ToolDefinition {
	return DefDelegateSendNamed(DefaultResultToolName)
}

// DefDelegateSendNamed is DefDelegateSend for a session whose result tool is
// named resultTool.
func DefDelegateSendNamed(resultTool string) llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "delegate_send",
		Description: "Message (and wake) a direct child (`dlg_...`; use `" + resultTool + "` for parent).",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"to":          map[string]any{"type": "string", "description": "Child by `dlg_...` ID."},
				"content":     map[string]any{"type": "string", "description": "Content."},
				"max_wait_ms": map[string]any{"type": "integer", "description": "0 (default) sends/steers now; >0 waits if idle (`earlier_results`), fails `target_busy` if running."},
			},
			"required": []string{"to", "content"},
		},
	}
}

// ProjectRecipient is the delegate_send `to` value that addresses the running
// sessions of the caller's project in place of one receiver.
const ProjectRecipient = "project"

const (
	peerSendDescription = "A session ref as `to` leaves a message for another top-level session on this hub or a connected one, waking or resuming it. It is marked as coming from your session and gives no permission on its user's behalf. Message a session only when it changes what one of you does. A reply arrives later as a `<agent-peer-message>`; answer one by sending to its `from`."
	peerRefDescription  = "session ref (`local:...` or `<host>:...`) from `job_list` with `peers`, a notification's `from`, or `" + ProjectRecipient + "`, which sends to the running sessions of your project on every connected host"
	// A retry keeps the message ID of the send it repeats, so the hub answers
	// from its record of that send.
	retryMessageIDDescription = "The `messageId` of an earlier send, to retry it. A retry reaches again the receivers whose outcome was unknown or not yet attempted, and the hosts that were unreachable; with no content it sends the recorded text again."
	peerContentDescription    = "The text to send. Omit it only to retry by `retryMessageId`."
)

// WithPeerRecipient adds the hub's other sessions and the caller's project as
// recipients of a delegate_send definition.
func WithPeerRecipient(def llm.ToolDefinition) llm.ToolDefinition {
	def.Description += " " + peerSendDescription
	def.Parameters = CloneSchemaMap(def.Parameters)
	properties := def.Parameters["properties"].(map[string]any)
	properties["to"] = map[string]any{"type": "string", "description": "Child by `dlg_...` ID, a " + peerRefDescription + "."}
	properties["retryMessageId"] = map[string]any{"type": "string", "description": retryMessageIDDescription}
	properties["max_wait_ms"].(map[string]any)["description"] = "Children only. " + properties["max_wait_ms"].(map[string]any)["description"].(string)
	// A retry may carry no content: the hub sends the text it recorded.
	properties["content"] = map[string]any{"type": "string", "description": peerContentDescription}
	def.Parameters["required"] = []string{"to"}
	return def
}

// DefPeerSend defines delegate_send for a session without native delegates.
func DefPeerSend() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "delegate_send",
		Description: peerSendDescription,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"to":             map[string]any{"type": "string", "description": "A " + peerRefDescription + "."},
				"content":        map[string]any{"type": "string", "description": peerContentDescription},
				"retryMessageId": map[string]any{"type": "string", "description": retryMessageIDDescription},
			},
			"required": []string{"to"},
		},
	}
}

// DefModelList exposes a bounded read-only view of a startup-frozen model
// snapshot. Cursor values are opaque and snapshot-authenticated by the agent.
// Paging never re-enumerates a provider, so the description names the
// recovery paths for one whose startup enumeration failed: a delegate model
// override is checked against that provider's live listing at spawn
// (selectSubagentModel), and a resumed session captures a new snapshot.
func DefModelList() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "model_list",
		Description: "List startup-frozen models, paged by cursor, max_count, and max_bytes. `delegate` probes provider/model live if startup failed; resuming captures a fresh snapshot.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"cursor":    map[string]any{"type": "string", "description": "Opaque `next` cursor (keep matching bounds)."},
				"max_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 128, "description": "Max models per page (default 128)."},
				"max_bytes": map[string]any{"type": "integer", "minimum": 512, "maximum": 4096, "description": "Max bytes per page (default 4096)."},
			},
		},
	}
}

// DefJobWatch defines the job_watch tool, available to any session that can
// run jobs; cross-session sources authorize themselves. eventKinds are the
// model-facing session/job event-kind names available this session; they are
// interpolated into the description so the model can discover them (spec §5.11).
func DefJobWatch(eventKinds []string) llm.ToolDefinition {
	return DefJobWatchNamed(eventKinds, DefaultResultToolName)
}

// DefJobWatchNamed is DefJobWatch for a session whose result tool is named
// resultTool.
func DefJobWatchNamed(eventKinds []string, resultTool string) llm.ToolDefinition {
	strictFalse := false
	kinds := strings.Join(eventKinds, ", ")
	if kinds == "" {
		kinds = "none available this session"
	}
	desc := "Wake yourself later: set a timer (persistent sessions only) or watch a source you can observe. " +
		"On `create` of a source or timer watch, pass a trigger (`output_match`, `progress_interval_ms`, `events`, or a timer); granted cross-session sources like `parent` may omit triggers for all bounded public events. " +
		"Session-event watches require a running target; on a finished shell job, `output_match` scans retained output and pure `progress_interval_ms` returns a terminal catch-up. " +
		"Delivery is implicit and coalesces. Events (available: " + kinds + "). " + ObserverReporting(resultTool)
	return llm.ToolDefinition{
		Name:        "job_watch",
		Description: desc,
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"operation":            map[string]any{"type": "string", "description": "Watch operation.", "enum": []string{"create", "list", "inspect", "clear"}},
				"watch_id":             map[string]any{"type": "string", "description": "Watch ID (required for inspect or clear)."},
				"source":               map[string]any{"type": []string{"string", "null"}, "description": "`self`, `parent`, `dlg_...`, or shell `job_id` (defaults to `self` for timers only)."},
				"output_match":         map[string]any{"type": []string{"string", "null"}, "description": "RE2 regex on rolling 4096-byte job output."},
				"progress_interval_ms": map[string]any{"type": []string{"integer", "null"}, "description": "Concrete shell job progress interval in ms (1000-3600000)."},
				"after_seconds":        map[string]any{"type": []string{"integer", "null"}, "description": "One-shot delay in seconds (60 to 86400); source self only."},
				"repeat_seconds":       map[string]any{"type": []string{"integer", "null"}, "description": "Repeat interval in seconds (60 to 3600); source self only."},
				"note":                 map[string]any{"type": []string{"string", "null"}, "description": "Note delivered on each fire."},
				"events": map[string]any{
					"type":        []string{"array", "null"},
					"items":       map[string]any{"type": "string"},
					"description": "Event kinds.",
				},
				"every": map[string]any{
					"type":        []string{"integer", "null"},
					"description": "Fire every Nth match (default 1; >1 requires one event kind).",
				},
				"event_filter": map[string]any{
					"type":                 []string{"object", "null"},
					"additionalProperties": false,
					"description":          "`assistant.tool` filter (requires `events: [\"assistant.tool\"]`).",
					"properties": map[string]any{
						"tool_name": map[string]any{"type": "string", "description": "Canonical tool name."},
						"status":    map[string]any{"type": "string", "description": "Outcome.", "enum": []string{"ok", "error"}},
					},
				},
			},
			"required": []string{"operation"},
		},
	}
}

func DefJobStatus() llm.ToolDefinition {
	return DefJobStatusNamed(DefaultResultToolName)
}

// EndTurnToWait is the guidance for an agent that has nothing else to do until
// its background work finishes: yield quietly when the session can be woken.
// It is the one mode-neutral wording shared by the job tool descriptions, the
// refusals of wait-shaped calls, and the repetition nudge.
func EndTurnToWait(resultTool string) string {
	if resultTool == "" {
		return "While idle on background work, end your turn without calling a tool only when an existing watch or running work can wake this session; otherwise arrange a wake source or deliver your final response."
	}
	return "While idle on background work, yield quietly with `" + resultTool + "` (`next=\"log_quietly_and_end_turn\"`, brief wait note; `next=\"send_and_continue\"` to update) only when an existing watch or running work can wake this session; otherwise arrange a wake source or finish with `" + resultTool + "` (`next=\"send_and_end_turn\"`, including any required `output`)."
}

// DefJobStatusNamed is DefJobStatus for a session whose result tool is named
// resultTool.
func DefJobStatusNamed(resultTool string) llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name:        "job_status",
		Description: "Inspect one job or delegate (status, phase, timings, transcript_ref; unchanged repeat polls refused). " + EndTurnToWait(resultTool) + " Read output via `read_transcript(transcript_ref)`.",
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"job_id": map[string]any{"type": "string", "description": "Shell `job_id` or delegate `dlg_...` ID."},
			},
			"required": []string{"job_id"},
		},
	}
}

func DefJobList() llm.ToolDefinition {
	return DefJobListNamed(DefaultResultToolName)
}

var jobListStatusEnum = func() []any {
	names := appwire.JobListStatusFilterNames()
	out := make([]any, len(names))
	for i, name := range names {
		out[i] = name
	}
	return out
}()

// DefJobListNamed is DefJobList for a session whose result tool is named
// resultTool.
func DefJobListNamed(resultTool string) llm.ToolDefinition {
	strictFalse := false
	statusEnum := append([]any(nil), jobListStatusEnum...)
	typeEnum := []any{"shell", "delegate"}
	return llm.ToolDefinition{
		Name:        "job_list",
		Description: "List jobs, delegates, and watches (newest first). " + EndTurnToWait(resultTool) + " " + ObserverReporting(resultTool) + " Read transcripts for audit or diagnosis; terminal statuses include command_exited_nonzero and command_killed.",
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"status": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string", "enum": statusEnum},
					"description": "Filter by status.",
				},
				"type": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string", "enum": typeEnum},
					"description": "Filter by type.",
				},
				"include_nested":      map[string]any{"type": "boolean", "default": false, "description": "Include child-session rows."},
				"include_descendants": map[string]any{"type": "boolean", "default": false, "description": "Walk live descendant tree."},
				"limit":               map[string]any{"type": "integer", "default": 50, "maximum": 100, "description": "Max rows."},
				"offset":              map[string]any{"type": "integer", "default": 0, "description": "Listing start offset."},
			},
			"required": []any{},
		},
	}
}

// WithPeerListing adds the argument that lists the hub's other sessions to a
// job_list definition.
func WithPeerListing(def llm.ToolDefinition) llm.ToolDefinition {
	def.Description += " Pass `peers` alone to list the other running sessions on this hub and connected ones, and what each says it is working on; check it before changing shared work such as a branch, a pull request, or files outside your worktree."
	def.Parameters = CloneSchemaMap(def.Parameters)
	def.Parameters["properties"].(map[string]any)["peers"] = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"search": map[string]any{"type": "string", "description": "Case-insensitive text to find in a session's name, project, directory, branch, task or whiteboard."},
			"cursor": map[string]any{"type": "string", "description": "`nextCursor` from the previous page."},
		},
		"description": "List other running sessions (`{}` for all).",
	}
	return def
}

func DefJobStop() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "job_stop",
		Description: "Cancel a shell job or delegate without deleting output or history (recursively stops a delegate's jobs).",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"job_id":           map[string]any{"type": "string", "description": "Shell `job_id` or delegate `dlg_...` ID."},
				"max_wait_ms":      map[string]any{"type": "integer", "description": "0 (default) returns now; >0 waits ms for settlement."},
				"include_children": map[string]any{"type": "boolean", "default": false, "description": "Also stop nested child shell jobs."},
			},
			"required": []string{"job_id"},
		},
	}
}

func DefGrep() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "grep",
		Description: "Search files by regex (skips dotfiles/gitignored unless in `glob_filter`).",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"pattern":          map[string]any{"type": "string", "description": "Regex; plain words match literally. Sandboxed searches use Go RE2; eligible unconfined searches use ripgrep's regex syntax when ripgrep is available."},
				"path":             map[string]any{"type": "string", "description": "File or dir."},
				"glob_filter":      map[string]any{"type": "string", "description": "File glob (e.g. `*.go`)."},
				"case_insensitive": map[string]any{"type": "boolean", "description": "Ignore case."},
				"max_results": map[string]any{
					"type":        "integer",
					"default":     100,
					"description": "Max results.",
				},
				"context_lines": map[string]any{
					"type":        "integer",
					"default":     0,
					"description": "Context lines (0-10).",
				},
				"output_mode": map[string]any{
					"type":        "string",
					"enum":        []any{"content", "files_with_matches", "count"},
					"default":     "content",
					"description": "Output mode.",
				},
			},
			"required": []string{"pattern"},
		},
	}
}

func DefGlob() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "glob",
		Description: "Find files by recursive glob (skips dotfiles/gitignored by default).",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"pattern":         map[string]any{"type": "string", "description": "Glob pattern."},
				"path":            map[string]any{"type": "string", "description": "Base dir."},
				"include_ignored": map[string]any{"type": "boolean", "default": false, "description": "Include dotfiles and gitignored paths."},
			},
			"required": []string{"pattern"},
		},
	}
}

func DefApplyPatch() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "apply_patch",
		Description: `Apply a v4a patch for creating, modifying, or deleting files (not unified diff) wrapped in *** Begin Patch ... *** End Patch.
Headers: *** Add File: <path> (every line prefixed with +), *** Delete File: <path>, *** Update File: <path> (optional *** Move to: <new path>, then @@ [scope] hunks with space context, - removed, + added; ~3 lines context, or enough context / an @@ scope header to uniquely identify the intended occurrence when context matches more than once).
Paths resolve from cwd (use absolute paths outside cwd). Use scripting for bulk search-and-replace. Always end with *** End Patch and copy exact lines and indentation from read_file.`,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"patch": map[string]any{"type": "string", "description": "Complete v4a patch (*** Begin Patch ... *** End Patch)."},
			},
			"required": []string{"patch"},
		},
	}
}

func DefWebFetch() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "web_fetch",
		Description: "Fetch a URL as markdown and answer a question.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"url":      map[string]any{"type": "string", "description": "HTTP(S) URL."},
				"question": map[string]any{"type": "string", "description": "Question."},
			},
			"required": []string{"url", "question"},
		},
	}
}

// DefaultResultToolName is the result tool's name unless a session renames it
// (SessionConfig.ResultToolName). Tool descriptions that teach the result tool
// are built from the configured name by the Def...Named constructors.
const DefaultResultToolName = "communicate"

// CommunicateNext values select what happens after a communicate call.
const (
	CommunicateNextSendAndEndTurn       = schema.CommunicateNextSendAndEndTurn
	CommunicateNextSendAndAwaitAnswer   = schema.CommunicateNextSendAndAwaitAnswer
	CommunicateNextSendAndContinue      = schema.CommunicateNextSendAndContinue
	CommunicateNextLogQuietlyAndEndTurn = schema.CommunicateNextLogQuietlyAndEndTurn
)

// communicateDescription builds the communicate tool description for either a
// human-partner session or a delegate session from one shared template so the
// turn-end, update, quiet-yield, and output contracts stay in sync. It names no
// output fields because a bound result schema replaces the default output shape
// (provider.WithCommunicateOutputSchema).
func communicateDescription(audience, finalUse string) string {
	return "Message " + audience +
		". Default next=\"send_and_end_turn\" ENDS YOUR TURN IMMEDIATELY (use only " + finalUse +
		"); use next=\"send_and_continue\" for mid-work updates, or next=\"log_quietly_and_end_turn\" (wait note only) when waiting on background work. " +
		"Include `output` only on `send_and_end_turn` (required when a result schema is bound; omit on updates and quiet yields)."
}

// communicateNextDescription builds the `next` enum parameter description for
// partner and delegate communicate definitions, leading with send_and_continue
// so models see the mid-work update option before the turn-ending default.
func communicateNextDescription(updateTarget, finalKind, quietEffect string) string {
	return "`send_and_continue`: update" + updateTarget +
		" and keep working; `send_and_end_turn`: ENDS TURN with " + finalKind +
		"; `log_quietly_and_end_turn`: quiet wait note" + quietEffect + " and end turn."
}

func DefCommunicate() llm.ToolDefinition {
	return DefCommunicateNamed(DefaultResultToolName)
}

func DefCommunicateNamed(name string) llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name:        name,
		Description: communicateDescription("your partner/caller", "when complete and verified"),
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"content": map[string]any{
					"type":        "string",
					"description": "Reply, update, or wait note.",
				},
				"next": map[string]any{
					"type":        "string",
					"enum":        slices.Clone(schema.CommunicateNextValues),
					"default":     CommunicateNextSendAndEndTurn,
					"description": communicateNextDescription("", "your final reply", ""),
				},
				"output": map[string]any{
					"type":                 "object",
					"description":          "Structured result (`send_and_end_turn` only; required when a result schema is bound).",
					"additionalProperties": false,
					"properties": map[string]any{
						"message": map[string]any{"type": "string", "description": "Summary."},
						"data": map[string]any{
							"type":                 "object",
							"description":          "JSON data.",
							"additionalProperties": true,
							"properties":           map[string]any{},
						},
						"artifacts": map[string]any{
							"type":        "array",
							"description": "Paths or URIs.",
							"items":       map[string]any{"type": "string"},
						},
					},
				},
			},
			"required": []string{"content"},
		},
	}
}

// ObserverReporting is how an observer sidecar talks to the session it
// watches through resultTool, shared by every tool description and error that
// teaches it.
func ObserverReporting(resultTool string) string {
	if resultTool == "" {
		return "Observers: reply with readiness/findings or end the turn quietly while waiting."
	}
	return "Observers: `" + resultTool + "` (`next=\"send_and_end_turn\"`) ready/findings, `next=\"send_and_continue\"` update, `next=\"log_quietly_and_end_turn\"` quiet."
}

// WithCommunicateDelegateUpdates returns a copy of a communicate definition
// worded for a delegate: next="send_and_continue" sends an update its parent
// receives, next="send_and_end_turn" (or omitted) its report or an observer
// readiness line, and next="log_quietly_and_end_turn" a quiet yield with a
// note. The output schema stays as the caller built it.
func WithCommunicateDelegateUpdates(def llm.ToolDefinition) llm.ToolDefinition {
	params := CloneSchemaMap(def.Parameters)
	props, _ := params["properties"].(map[string]any)
	if message, ok := props["content"].(map[string]any); ok {
		message["description"] = "Report, update, or wait note."
	}
	if nextProp, ok := props["next"].(map[string]any); ok {
		nextProp["description"] = communicateNextDescription(" your parent", "your report or readiness line", " without waking your parent")
	}
	def.Description = communicateDescription("your parent agent", "for your report or readiness line")
	def.Parameters = params
	return def
}

// SchemaEnumContains reports whether a JSON-schema enum property (whether
// typed as []string in Go or []any after a JSON round-trip) contains target.
func SchemaEnumContains(raw any, target string) bool {
	switch enum := raw.(type) {
	case []string:
		return slices.Contains(enum, target)
	case []any:
		for _, v := range enum {
			if s, ok := v.(string); ok && s == target {
				return true
			}
		}
	}
	return false
}

// WithCommunicateAwaitAnswer returns a copy of a communicate definition for a
// session with a human partner to ask, adding send_and_await_answer: it ends
// the turn flagged for the partner's answer instead of finishing the work. The
// output schema and every other next value stay as the caller built them.
func WithCommunicateAwaitAnswer(def llm.ToolDefinition) llm.ToolDefinition {
	params := CloneSchemaMap(def.Parameters)
	props, _ := params["properties"].(map[string]any)
	if nextProp, ok := props["next"].(map[string]any); ok {
		if SchemaEnumContains(nextProp["enum"], schema.CommunicateNextSendAndAwaitAnswer) {
			return def
		}
		nextProp["enum"] = slices.Clone(schema.CommunicateNextValuesWithAwaitAnswer)
		nextProp["description"] = communicateNextDescription("", "your final reply", "") +
			" `send_and_await_answer`: ENDS TURN and waits on your partner's answer or action."
	}
	def.Description += " Use next=\"send_and_await_answer\" when stopping because your partner must answer or act."
	def.Parameters = params
	return def
}

// WithCommunicateDelegatePointer returns a copy of a communicate definition
// that also points to delegate_send, for a session that can message its own
// delegates. communicate only reaches a human partner or a parent, so without
// the pointer a model answering its delegate's question reaches for it.
func WithCommunicateDelegatePointer(def llm.ToolDefinition) llm.ToolDefinition {
	def.Description += " Use `delegate_send` for delegates."
	return def
}

func DefTaskList(effortLevels []string) llm.ToolDefinition {
	addReasoningSchema := map[string]any{
		"type":        "string",
		"description": "Effort (default/\"inherit\": session).",
	}
	updateReasoningSchema := map[string]any{
		"type":        "string",
		"description": "Effort (\"inherit\": unchanged).",
	}
	if len(effortLevels) > 0 {
		// "inherit" rides along so a strict-mode provider (which force-requires
		// every property) still lets the model decline to override.
		enum := append(append([]string(nil), effortLevels...), "inherit")
		addReasoningSchema["enum"] = enum
		updateReasoningSchema["enum"] = append([]string(nil), enum...)
	}
	strictFalse := false
	return llm.ToolDefinition{
		Name:        "task_list",
		Description: "View (`{}`) or edit (`add`/`update`); finishing one auto-starts next. One `in_progress` task at a time; complete or defer the current one in the same `update` to switch.",
		// Strict is explicitly false: the OpenAI Responses adapter defaults
		// strict=true when unset and force-requires every nested property,
		// which would force strict-mode models to emit "status": "" (enum
		// violation) or "depends_on": [] on every update item. Opting out keeps
		// optional fields genuinely omittable. Some models send them anyway,
		// so tasktool.NormalizeArgs drops update values that mean no change.
		Strict: &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"add": map[string]any{
					"type":        "array",
					"description": "Tasks to add.",
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"type": map[string]any{
								"type":        "string",
								"enum":        []string{"research", "implement", "verify", "fix"},
								"default":     "implement",
								"description": "Kind.",
							},
							"description": map[string]any{"type": "string", "description": shortTaskTitleDescription},
							"prompt":      map[string]any{"type": "string", "description": "Instruction."},
							"depends_on": map[string]any{
								"type":        "array",
								"items":       map[string]any{"type": "integer"},
								"description": "Prereq IDs.",
							},
							"reasoning_effort": addReasoningSchema,
						},
						"required": []string{"description", "prompt"},
					},
				},
				"update": map[string]any{
					"type":        "array",
					"description": "Updates by `id`.",
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties": map[string]any{
							"id":     map[string]any{"type": "integer", "description": "ID."},
							"status": map[string]any{"type": "string", "enum": []string{"open", "in_progress", "done", "cancelled"}, "description": "Status."},
							"notes":  map[string]any{"type": "string", "description": "Notes."},
							"depends_on": map[string]any{
								"type":        []string{"array", "null"},
								"items":       map[string]any{"type": "integer"},
								"description": "Replace prereqs ([0] clears).",
							},
							"reasoning_effort": updateReasoningSchema,
						},
						"required": []string{"id"},
					},
				},
			},
		},
	}
}

func DefUseSkill() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "use_skill",
		Description: "Load a catalog skill or a skill's companion doc (pass doc relative to the skill directory).",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"skill_name": map[string]any{"type": "string", "description": "Name."},
				"doc":        map[string]any{"type": "string", "description": "Optional relative companion doc path (e.g. references/api-reference.md)."},
			},
			"required": []string{"skill_name"},
		},
	}
}

// DefFindSessionTranscripts defines the corpus-discovery tool. It never takes a
// transcript_ref — it returns refs. Modes are filter combinations on one shape.
func DefFindSessionTranscripts() llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name:        "find_session_transcripts",
		Description: "Search archived sessions (`{}` lists recent; repeat `children_of` on child refs for deeper levels) and return `transcript_ref` handles for `read_transcript`. Snippets with `seq: -1` are display markers only.",
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"query":          map[string]any{"type": "string", "description": "Case-insensitive substring (no regex or boolean operators)."},
				"children_of":    map[string]any{"type": "string", "description": "Parent transcript_ref for direct children (overrides query)."},
				"kind":           map[string]any{"type": "string", "enum": []string{"root", "subagent", "fork", "any"}, "description": "Lineage kind."},
				"has_children":   map[string]any{"type": "boolean", "description": "Require children."},
				"min_turns":      map[string]any{"type": "integer", "description": "Min turns."},
				"max_turns":      map[string]any{"type": "integer", "description": "Max turns."},
				"updated_after":  map[string]any{"type": "string", "description": "RFC3339 min time."},
				"updated_before": map[string]any{"type": "string", "description": "RFC3339 max time."},
				"scope":          map[string]any{"type": "string", "enum": []string{"current_project", "all_projects"}, "default": "current_project", "description": "Search scope."},
				"limit":          map[string]any{"type": "integer", "default": 10, "description": "Max results (max 50)."},
			},
		},
	}
}

// DefDoctorEvener defines the read-only in-process doctor data plane: the
// same commands and result shapes as the `evener doctor` CLI, executed against
// the session's own state root by default so inspection never depends on a
// shell, PATH, or cwd. Mirrors the doctoring-evener skill's command table.
//
// The command enum lives here as the single source: the definition's schema
// and the agent-layer dispatcher both derive from DoctorEvenerCommands, so
// the tool surface and dispatch cannot drift.
func DoctorEvenerCommands() []string {
	return []string{"locate", "transcript", "apilog", "jobs", "mutations", "watches", "tree", "turnids", "sessions", "audit", "plugins", "lifecycle", "harnesses"}
}

// DoctorEvenerSelectorDialect is the selector grammar phrase shared by the
// definition's prose and the agent-layer dispatcher's usage errors, so the
// schema and the errors cannot drift apart.
const DoctorEvenerSelectorDialect = "local:<id>, proj:<project-id>:<id>, or bare <id>"

// DoctorSessionsDefaultSince bounds a doctor_evener sessions census that names
// no since. A state root can hold tens of thousands of sessions; an unbounded
// census from a turn would run for the better part of an hour.
const DoctorSessionsDefaultSince = 7 * 24 * time.Hour

// doctorSessionsDefaultSinceText renders the default in the duration syntax
// the since argument accepts.
var doctorSessionsDefaultSinceText = fmt.Sprintf("%dh", int(DoctorSessionsDefaultSince.Hours()))

func DefDoctorEvener() llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name:        "doctor_evener",
		Description: "Read-only forensic inspection of Evener state (`evener doctor`). Load `doctoring-evener` before diagnosing or running runbooks.",
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"command": map[string]any{
					"type":        "string",
					"enum":        DoctorEvenerCommands(),
					"description": "Subcommand.",
				},
				"selector":  map[string]any{"type": "string", "description": DoctorEvenerSelectorDialect + " (required by locate/transcript/apilog/jobs/mutations/watches/tree; rejected by sessions/audit/turnids/plugins/lifecycle/harnesses)."},
				"state_dir": map[string]any{"type": "string", "description": "State root override (rejected by plugins/lifecycle/harnesses)."},
				"count":     map[string]any{"type": "string", "description": "transcript: count tool calls."},
				"health":    map[string]any{"type": "boolean", "description": "transcript/apilog: health."},
				"range":     map[string]any{"type": "string", "description": "transcript: turn window."},
				"text_max":  map[string]any{"type": "integer", "description": "transcript: per-turn byte cap."},
				"full_text": map[string]any{"type": "boolean", "description": "transcript: uncapped text."},
				"empty":     map[string]any{"type": "boolean", "description": "apilog: empty replies."},
				"errors":    map[string]any{"type": "boolean", "description": "apilog: errors only."},
				"cache_spikes": map[string]any{
					"type":        "boolean",
					"description": "apilog: uncached >= threshold.",
				},
				"threshold": map[string]any{"type": "integer", "description": "apilog: cache_spikes floor."},
				"summary":   map[string]any{"type": "boolean", "description": "apilog: aggregate only."},
				"validate":  map[string]any{"type": "boolean", "description": "apilog: integrity scan."},
				"recompute": map[string]any{
					"type":        "boolean",
					"description": "apilog: recompute from bodies.",
				},
				"job_id":   map[string]any{"type": "string", "description": "jobs: filter job_id."},
				"watch_id": map[string]any{"type": "string", "description": "watches: filter watch_id."},
				"self_loops": map[string]any{
					"type":        "boolean",
					"description": "watches: loop hits only.",
				},
				"depth":     map[string]any{"type": "integer", "description": "tree: max depth."},
				"observers": map[string]any{"type": "boolean", "description": "tree: with observers."},
				"since":     map[string]any{"type": "string", "description": "sessions/audit/turnids: window (sessions default " + doctorSessionsDefaultSinceText + "; audit requires sessions XOR since)."},
				"bucket":    map[string]any{"type": "string", "description": "sessions/turnids: bucket ID."},
				"runbook":   map[string]any{"type": "string", "description": "audit: runbook name (required for audit)."},
				"sessions":  map[string]any{"type": "string", "description": "audit: CSV selectors (audit requires sessions XOR since)."},
				"harness":   map[string]any{"type": "string", "description": "harnesses: report one ACP profile id."},
			},
			"required": []string{"command"},
		},
	}
}

// DefManageWorktree defines the manage_worktree lifecycle tool (spec §2): a
// single tool with an operation enum, mirroring task_list's action pattern.
// Args are flattened across operations rather than split per-op in the
// schema; which args apply to which operation is documented in the
// description and enforced by the handler, not the schema. Each arg's own
// description names the operations that read it.
func DefManageWorktree() llm.ToolDefinition {
	desc := "Manage git worktrees for isolated, parallel, or risky work. `sweep` removes every managed worktree in this project that has no unmerged work; `remove` with `name` and `delete_branch=true` clears one lane. `dispose` permanently ends a delegate."
	return llm.ToolDefinition{
		Name:        "manage_worktree",
		Description: desc,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"operation": map[string]any{
					"type":        "string",
					"description": "Worktree operation.",
					"enum":        []string{"create", "list", "switch", "adopt", "exit", "remove", "sweep", "unlock", "dispose"},
				},
				"name": map[string]any{
					"type":        "string",
					"description": "Worktree/branch name (required for create/remove; switch needs name XOR path).",
				},
				"id": map[string]any{
					"type":        "string",
					"description": "Delegate ID (`dlg_...`, required for unlock/dispose).",
				},
				"base_ref": map[string]any{
					"type":        "string",
					"description": "Base ref for create (default HEAD).",
				},
				"path": map[string]any{
					"type":        "string",
					"description": "Worktree path (required for adopt; switch needs name XOR path).",
				},
				"force": map[string]any{
					"type":        "boolean",
					"description": "Override merge-safety check (keeps dirty edits safe).",
				},
				"force_dirty": map[string]any{
					"type":        "boolean",
					"description": "Discard uncommitted changes.",
				},
				"keep_branch": map[string]any{
					"type":        "boolean",
					"description": "dispose: remove the worktree and keep its branch, merged or not.",
				},
				"delete_branch": map[string]any{
					"type":        "boolean",
					"description": "Also delete branch on remove.",
				},
				"orphaned_delegate_days": map[string]any{
					"type":        "number",
					"description": "Sweep only: also release locked delegate lanes whose parent session is gone or inactive this many days (default 0; positive min ~0.00072).",
				},
				"limit": map[string]any{
					"type":        "integer",
					"default":     15,
					"minimum":     1,
					"maximum":     15,
					"description": "List limit.",
				},
				"offset": map[string]any{
					"type":        "integer",
					"default":     0,
					"minimum":     0,
					"description": "List start offset.",
				},
			},
			"required": []string{"operation"},
		},
	}
}

// DefManageWorktreeDisposeOnly is the dispose-only variant of manage_worktree
// (delegate-lane disposal spec §P1 "Availability"). It is served — under the
// same tool name — to a worktree-isolated coordinator: a delegate spawned with
// isolation:"worktree" that itself carries a delegation allowance. Such a
// session lives inside its own lane; letting it create/switch/remove/sweep
// worktrees would let it disturb the sibling lanes its parent created (see
// rootOnlyWorktreeTools), so the schema exposes only the dispose operation —
// retiring its OWN sub-delegates' lanes. The registry can add or remove only
// whole tools, not individual operations, so the handler enforces the same
// restriction in-line (session_worktree.go / delegate_dispatch.go).
func DefManageWorktreeDisposeOnly() llm.ToolDefinition {
	desc := "Dispose one of your own delegates' isolation worktree lanes by `id`: unlocks, removes worktree, deletes branch (kept with `keep_branch`), and permanently ends the delegate."
	return llm.ToolDefinition{
		Name:        "manage_worktree",
		Description: desc,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"operation": map[string]any{
					"type":        "string",
					"description": "Worktree operation.",
					"enum":        []string{"dispose"},
				},
				"id": map[string]any{
					"type":        "string",
					"description": "Delegate ID (`dlg_...`, required).",
				},
				"force": map[string]any{
					"type":        "boolean",
					"description": "Discard unmerged commits (keeps uncommitted edits).",
				},
				"force_dirty": map[string]any{
					"type":        "boolean",
					"description": "Discard uncommitted changes.",
				},
				"keep_branch": map[string]any{
					"type":        "boolean",
					"description": "dispose: remove the worktree and keep its branch, merged or not.",
				},
			},
			"required": []string{"operation"},
		},
	}
}

// DefReadTranscript defines the retained-evidence reader for session, job, and
// artifact references. Its descriptions mirror the executor's ref-specific
// operation and compatibility rules.
func DefReadTranscript() llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name: "read_transcript",
		Description: "Read retained evidence by `transcript_ref`: a session ref (`current` or `local:<session_id>` from `find_session_transcripts`), `job:<job_id>` (from `job_status`, `job_list`, windowed shell output, or watch frames), or `artifact:<id>`. " +
			"Session refs accept `format`, `range`, and `expand_turn` (markdown only; `offset_bytes` continues in fixed 16 KiB pages). " +
			"`job:` (with `job_status` and `retained_start_bytes`) and `artifact:` refs accept `offset_bytes` and `output_match` with `context_lines`. " +
			"Read retained output once available, instead of polling for completion.",
		Strict: &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"transcript_ref": map[string]any{"type": "string", "description": "`current`, `local:<session_id>` (from `find_session_transcripts`), `job:<job_id>`, or `artifact:<id>`."},
				"format":         map[string]any{"type": []any{"string", "null"}, "enum": []any{"outline", "markdown", "jsonl", nil}, "description": "Session output format (default markdown)."},
				"range":          map[string]any{"type": []any{"string", "null"}, "description": "Turn window (`12-40`, `last:40`, or `start:40`)."},
				"expand_turn":    map[string]any{"type": []any{"integer", "null"}, "minimum": 0, "description": "Session markdown only: expand any semantic Turn N as byte-paged transcript_v2_jsonl."},
				"offset_bytes":   map[string]any{"type": "integer", "minimum": 0, "description": "Continuation byte offset for `expand_turn`, or raw start for `job:`/`artifact:`."},
				"output_match":   map[string]any{"type": []any{"string", "null"}, "maxLength": 65_536, "description": "RE2 regex for job:/artifact: search."},
				"context_lines": map[string]any{
					"type":        []any{"integer", "null"},
					"minimum":     0,
					"maximum":     10,
					"description": "Context lines (default 0; requires output_match).",
				},
			},
		},
	}
}

// DefAskUser defines the ask_user tool: structured, mostly multiple-choice
// questions that end the model's turn at the asking round's boundary. Strict is
// false because multi_select/why/if_unanswered/recommended are all optional.
func DefAskUser() llm.ToolDefinition {
	return DefAskUserNamed(DefaultResultToolName)
}

// DefAskUserNamed is DefAskUser for a session whose result tool is named
// resultTool.
func DefAskUserNamed(resultTool string) llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name: "ask_user",
		Description: "Ask structured questions. Ends your turn after the round and waits indefinitely for the answer. " +
			"First try to resolve the question yourself with tools, and finish independent work before asking. " +
			"Multiple questions? Call multiple times per round (`" + resultTool + "` in the same round still delivers). " +
			"The harness adds an \"Other\" free-text option and \"you decide\". " +
			"Replies arrive as `[answers]` (choice, free text, \"you decide\", fallback, or skipped: use best judgment, state assumptions, and do not re-ask) or prose; read any user note, which may override a choice.",
		Strict: &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"questions": map[string]any{
					"type":        "array",
					"description": "Questions.",
					"minItems":    1,
					"maxItems":    4,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"header":   map[string]any{"type": "string", "description": "Optional label (default Question N)."},
							"question": map[string]any{"type": "string", "description": "Question text."},
							"options": map[string]any{
								"type":        "array",
								"description": "Unique-label options.",
								"minItems":    2,
								"maxItems":    5,
								"items": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"label":       map[string]any{"type": "string", "description": "Unique label."},
										"description": map[string]any{"type": "string", "description": "Option description."},
										"recommended": map[string]any{"type": "boolean", "description": "Recommend at most one option (put it first)."},
									},
									"required": []string{"label", "description"},
								},
							},
							"multi_select": map[string]any{"type": "boolean", "default": false, "description": "Allow multiple selections."},
							"why":          map[string]any{"type": "string", "description": "What the answer changes."},
							"if_unanswered": map[string]any{
								"type":        "string",
								"description": "Proposed fallback the user can accept (if skipped, use judgment and state the assumption).",
							},
						},
						"required": []string{"question", "options"},
					},
				},
			},
			"required": []string{"questions"},
		},
	}
}

// DefUpdateGoal returns the tool definition for update_goal.
// The model calls this to declare the active goal complete or blocked.
func DefUpdateGoal() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "update_goal",
		Description: `Mark the active session goal complete or blocked. ` +
			`"complete" only when the objective is genuinely achieved and verified ` +
			`per the goal guidance; "blocked" only when truly stuck per that guidance.`,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"status": map[string]any{
					"type":        "string",
					"enum":        []string{"complete", "blocked"},
					"description": "complete: genuinely achieved and verified; blocked: truly stuck.",
				},
			},
			"required": []string{"status"},
		},
	}
}

// DefNotesAgentSet returns the tool definition for notes_agent_set.
// The model calls this to keep its session whiteboard current: a short capsule
// of the session for a manager (mission and progress, "Now:", "Next:").
// (Agent tool, not a hub RPC: the daemon handles notes/agent/set in session.
// Tool names cannot contain slashes — see llm.ValidateToolName — so the agent
// tool uses snake_case.)
func DefNotesAgentSet() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name: "notes_agent_set",
		Description: `Replace your session whiteboard (under 600 characters, plain words with no paths, IDs, or jargon). ` +
			`The whole whiteboard is a single ` + "`content`" + ` string containing three parts on separate lines: a short mission/progress summary, a "Now:" line, and one or two "Next:" lines. ` +
			`Update when a phase finishes, the plan changes, you are blocked, and before your final report.`,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"content": map[string]any{
					"type":        "string",
					"description": "The whole whiteboard in one string: the mission/progress line, a \"Now:\" line, and \"Next:\" lines (empty clears it).",
				},
			},
			"required": []string{"content"},
		},
	}
}

// DefUrlsAdd returns the tool definition for urls_add.
// The model calls this to add a URL to the session's shared URL list.
// (Agent tool, not a hub RPC: the daemon handles urls/add in session.)
func DefUrlsAdd() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "urls_add",
		Description: `Add an http(s), file:///, or relative path (prefix with "./" if the first segment has a colon) to the session URL list, updating any matching entry's label.`,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"url": map[string]any{
					"type":        "string",
					"description": "URL or relative path.",
				},
				"label": map[string]any{
					"type":        "string",
					"description": "Optional short label.",
				},
			},
			"required": []string{"url"},
		},
	}
}

// DefUrlsRemove returns the tool definition for urls_remove.
// The model calls this to remove a URL list entry by its id.
// (Wire RPC method: urls/remove.)
func DefUrlsRemove() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "urls_remove",
		Description: `Remove a URL entry by its entry ID.`,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"id": map[string]any{
					"type":        "string",
					"description": "URL entry ID.",
				},
			},
			"required": []string{"id"},
		},
	}
}

// DefNotesRead returns the tool definition for notes_read.
// The model calls this to read the current shared notes and URL list.
// (Wire read: notes/read.)
func DefNotesRead() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "notes_read",
		Description: `Read the human's whiteboard, your whiteboard, and the shared URL list.`,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           map[string]any{},
		},
	}
}
