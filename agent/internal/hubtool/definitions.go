// Package hubtool defines Manager tool schemas and decodes their typed hub requests.
package hubtool

import (
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// WithStrictOff marks a composed Manager definition non-strict: its schema
// carries optional and mutually exclusive ordinary/Manager branches, which
// strictification would turn into required-everything.
func WithStrictOff(def llm.ToolDefinition) llm.ToolDefinition {
	strictFalse := false
	def.Strict = &strictFalse
	return def
}

// ControlDefinition advertises the typed action and arguments for session control.
func ControlDefinition(name string) llm.ToolDefinition {
	return WithStrictOff(llm.ToolDefinition{
		Name: name, Description: "Apply one typed human session control on the Manager hub. Returns the existing owner's result and authenticated Manager attribution.",
		Parameters: managerControlSchema(),
	})
}

// ReadDefinition composes the hub read branch with any available ordinary branch.
func ReadDefinition(def llm.ToolDefinition, ordinary bool) llm.ToolDefinition {
	var params map[string]any
	if ordinary {
		params = tool.CloneSchemaMap(def.Parameters)
	} else {
		params = map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	}
	props, _ := params["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		params["properties"] = props
	}
	hub := map[string]any{"type": "object", "additionalProperties": false}
	switch def.Name {
	case "job_list":
		hub = map[string]any{"type": "object", "anyOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"mode"}, "properties": map[string]any{
				"mode":             map[string]any{"type": "string", "enum": []string{"discovery"}},
				"cursor":           map[string]any{"type": "string"},
				"limit":            map[string]any{"type": "integer", "minimum": 0},
				"searchTerm":       map[string]any{"type": "string"},
				"statuses":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"sourceIds":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"includeSubagents": map[string]any{"type": "boolean"},
				"statusOnly":       map[string]any{"type": "boolean"},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"mode", "ref"}, "properties": map[string]any{
				"mode":     map[string]any{"type": "string", "enum": []string{"tasks"}},
				"ref":      map[string]any{"type": "string"},
				"offset":   map[string]any{"type": "integer", "minimum": 0},
				"limit":    map[string]any{"type": "integer", "minimum": 0},
				"snapshot": map[string]any{"type": "string"},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"mode", "ref", "resource"}, "properties": map[string]any{
				"mode":     map[string]any{"type": "string", "enum": []string{"activity"}},
				"ref":      map[string]any{"type": "string"},
				"resource": map[string]any{"type": "string", "enum": []string{"summary", "delegates", "jobs", "watches"}},
				"scope":    map[string]any{"type": "string"},
				"cursor":   map[string]any{"type": "string"},
				"limit":    map[string]any{"type": "integer", "minimum": 0},
			}},
		}}
		def.Description += " Manager hub discovery returns source-qualified sessions in your scope and every configured source, including empty hosts, at one builtAt moment. Local roster rows may carry activeTurnId, activeTurnStartedAt, quietForMs, and probeState (fresh or retained); crashed rows remain listed with status.type systemError and crashed true but cannot route live work. Sources reports answered, attempted-failed, skipped-unattached, or not-selected. Disk-index, alias, and remote rows omit local probe facts. Set hub.mode to discovery. Do not combine hub with ordinary job filters. Discovery rows are ordered by creation time, newest first, then by source-qualified ref, so successive reads are diffable; pass the returned nextCursor to continue after the last row of a page. statusOnly trims each row to its identity and lifecycle state, dropping preview, name, and per-job detail."
	case "model_list":
		hub["properties"] = map[string]any{"host": map[string]any{"type": "string"}, "cwd": map[string]any{"type": "string"}, "refresh": map[string]any{"type": "boolean"}}
		hub["required"] = []string{"host"}
		def.Description += " Manager hub models lists the selected host's available models and diagnostics. refresh waits for a fresh catalog."
	case "read_transcript":
		// The decoder treats these explicit zero values like omitted fields.
		// Keep those calls valid without allowing nonzero cross-branch bounds.
		turnWindow := map[string]any{"type": "object", "oneOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"latest"}, "properties": map[string]any{
				"latest": map[string]any{"type": "integer", "minimum": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"turn"}, "properties": map[string]any{
				"turn": map[string]any{"type": "string", "minLength": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"since", "limit"}, "properties": map[string]any{
				"since": map[string]any{"type": "string", "minLength": 1}, "limit": map[string]any{"type": "integer", "minimum": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"before"}, "properties": map[string]any{
				"before": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"turnId", "limit"}, "properties": map[string]any{
					"turnId": map[string]any{"type": "string", "minLength": 1}, "limit": map[string]any{"type": "integer", "minimum": 1},
				}},
			}},
		}}
		hub = map[string]any{"type": "object", "anyOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref"}, "properties": map[string]any{
				"ref":               map[string]any{"type": "string"},
				"jobId":             map[string]any{"type": "string", "enum": []string{""}},
				"cursor":            map[string]any{"type": "string"},
				"itemLimit":         map[string]any{"type": "integer"},
				"maxBytes":          map[string]any{"type": "integer", "enum": []int{0}},
				"turnWindow":        turnWindow,
				"itemTypes":         map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"messages", "agentMessage", "userMessage", "steering", "reasoning", "systemMessage", "commandExecution"}}},
				"previewBytes":      map[string]any{"type": "integer", "minimum": 0},
				"messageBytes":      map[string]any{"type": "integer", "minimum": 0},
				"windowBudgetBytes": map[string]any{"type": "integer", "minimum": 0},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref", "fetchCursor"}, "properties": map[string]any{
				"ref":         map[string]any{"type": "string"},
				"fetchCursor": map[string]any{"type": "string", "minLength": 1},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref", "jobId"}, "properties": map[string]any{
				"ref":         map[string]any{"type": "string"},
				"jobId":       map[string]any{"type": "string", "minLength": 1},
				"maxBytes":    map[string]any{"type": "integer"},
				"beforeBytes": map[string]any{"type": "integer"},
				"cursor":      map[string]any{"type": "string", "enum": []string{""}},
				"itemLimit":   map[string]any{"type": "integer", "enum": []int{0}},
			}},
		}}
		def.Description += " Manager hub reads a canonical owner ref. jobId selects job metadata in job_status, or bounded job output in read_transcript. read_transcript without jobId pages session history with cursor. Local JSONL, expansion, artifacts, and range arguments do not apply."
	default:
		hub = map[string]any{"type": "object", "anyOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref"}, "properties": map[string]any{
				"ref": map[string]any{"type": "string"}, "jobId": map[string]any{"type": "string"},
			}},
			map[string]any{"type": "object", "additionalProperties": false, "required": []string{"ref", "expected_ask_revision", "expected_ask_boot_generation"}, "properties": map[string]any{
				"ref":                          map[string]any{"type": "string"},
				"expected_ask_revision":        map[string]any{"type": "integer", "minimum": 0, "maximum": ^uint64(0)},
				"expected_ask_boot_generation": map[string]any{"type": "string", "pattern": `\S`},
				"offset":                       map[string]any{"type": "integer", "minimum": -int(^uint(0)>>1) - 1, "maximum": int(^uint(0) >> 1)},
				"limit":                        map[string]any{"type": "integer", "minimum": -int(^uint(0)>>1) - 1, "maximum": int(^uint(0) >> 1)},
			}},
		}}
		def.Description += " Manager hub reads a canonical owner ref. jobId selects job metadata. Any of expected_ask_revision, expected_ask_boot_generation, offset or limit selects a pending-ask page: supply ref and both observed ask identity fields, never jobId or job-output bounds. The read returns pendingAskPage with composites, total, nextOffset and calllessCount; nextOffset absent ends composite paging."
	}
	props["hub"] = hub
	required := params["required"]
	delete(params, "required")
	if ordinary {
		ordinaryBranch := map[string]any{"type": "object", "not": map[string]any{"type": "object", "required": []string{"hub"}}}
		if required != nil {
			ordinaryBranch["required"] = required
		}
		managerBranch := map[string]any{"type": "object", "required": []string{"hub"}, "properties": map[string]any{"hub": hub, "intent": map[string]any{"type": "string"}}, "additionalProperties": false}
		params["anyOf"] = []any{managerBranch, ordinaryBranch}
	} else {
		params["required"] = []string{"hub"}
	}
	// Strictification requires every property, breaking optional arguments and
	// mutually exclusive ordinary/Manager branches. Keep the validated schema.
	def.Parameters = params
	return WithStrictOff(def)
}

// managerInputFields are the delegate_send arguments that mark a call as
// input the hub applies to a session on the Manager's behalf.
var managerInputFields = []string{"input_mode", "input", "client_mutation_id", "expected_instance_id", "expected_ask_revision", "expected_ask_boot_generation"}

// HasManagerInput reports whether a delegate_send call carries a Manager input
// argument.
func HasManagerInput(args map[string]any) bool {
	for _, field := range managerInputFields {
		if _, present := args[field]; present {
			return true
		}
	}
	return false
}

// requiresAny is satisfied when at least one of fields is present.
func requiresAny(fields ...string) []any {
	anyOf := make([]any, 0, len(fields))
	for _, field := range fields {
		anyOf = append(anyOf, map[string]any{"type": "object", "required": []string{field}})
	}
	return anyOf
}

// disjointRequiresAny requires either field, with the second alternative
// excluding the first so no argument object satisfies both.
func disjointRequiresAny(first, second string) []any {
	return []any{
		map[string]any{"type": "object", "required": []string{first}},
		map[string]any{"type": "object", "required": []string{second}, "not": map[string]any{"type": "object", "required": []string{first}}},
	}
}

// SendDefinition composes the hub input branch with any available delegate
// send branch. With peers, a definition that offers the peer recipient keeps
// that form beside Manager input: a peer session ref alone is a message to
// that session, and the Manager input arguments select input the hub applies.
func SendDefinition(def llm.ToolDefinition, ordinary, peers bool) llm.ToolDefinition {
	manager := map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"to":         map[string]any{"type": "string", "description": "Canonical source-qualified session ref, not an owned delegate id."},
			"input_mode": map[string]any{"type": "string", "enum": []string{"start", "queue", "steer"}, "description": "Prefer steer for updates to work in progress. Use queue only when the message should wait until the current turn ends."},
			"content":    map[string]any{"type": "string"},
			"input": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
				"type": map[string]any{"type": "string"}, "text": map[string]any{"type": "string"}, "url": map[string]any{"type": "string"},
				"mediaType": map[string]any{"type": "string"}, "data": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"},
				"path": map[string]any{"type": "string"}, "metadata": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"mentions": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"kind": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "offset": map[string]any{"type": "integer"}}, "required": []string{"kind", "name", "offset"}}},
			}, "required": []string{"type"}}},
			"client_mutation_id":           map[string]any{"type": "string"},
			"expected_instance_id":         map[string]any{"type": "string"},
			"expected_ask_revision":        map[string]any{"type": "integer", "minimum": 0, "maximum": ^uint64(0)},
			"expected_ask_boot_generation": map[string]any{"type": "string", "pattern": `\S`},
		},
		"required": []string{"to", "input_mode", "client_mutation_id", "expected_instance_id"},
		"oneOf":    []any{map[string]any{"type": "object", "required": []string{"content"}}, map[string]any{"type": "object", "required": []string{"input"}}},
		"anyOf": []any{
			map[string]any{"type": "object", "required": []string{"expected_ask_revision", "expected_ask_boot_generation"}},
			map[string]any{"type": "object", "not": map[string]any{"type": "object", "anyOf": []any{
				map[string]any{"type": "object", "required": []string{"expected_ask_revision"}},
				map[string]any{"type": "object", "required": []string{"expected_ask_boot_generation"}},
			}}},
		},
	}
	def.Description += " To send input to a session in your Manager scope, set `to` to its canonical source-qualified ref and supply input_mode, client_mutation_id, expected_instance_id, and exactly one of content or typed input. Optionally supply both expected_ask_revision (zero is valid) and expected_ask_boot_generation to fence an answer against the observed pending set; omission keeps unfenced input behavior. These ask fields are not accepted on owned-delegate messages. The result is a human input receipt, not an owned delegate report. A notification does not answer a pending question."
	inputBranch := map[string]any{
		"type": "object", "required": manager["required"], "oneOf": manager["oneOf"], "anyOf": manager["anyOf"],
		"not": map[string]any{"type": "object", "required": []string{"max_wait_ms"}},
	}
	// A message to a child or a peer carries none of the Manager input arguments.
	messageBranch := map[string]any{"type": "object", "required": []string{"content"}, "not": map[string]any{"type": "object", "anyOf": requiresAny(managerInputFields...)}}
	if peers {
		// A retry carries the ID of the send it repeats, with or without new
		// text. The alternatives are disjoint: a provider that rewrites anyOf
		// to oneOf rejects an argument object that two alternatives accept, so
		// only the text alternative excludes a retry.
		delete(messageBranch, "required")
		messageBranch["anyOf"] = disjointRequiresAny("retryMessageId", "content")
		def.Description += " For a peer notification, set `to` to a peer session ref or `" + tool.ProjectRecipient + "` with content or retryMessageId and omit input_mode. Peer policy allows messages across projects and to other Managers without granting supervision."
	}
	toDescription := "An owned delegate_id (`dlg_...`) for ordinary messages, or a canonical source-qualified session ref with input_mode for Manager input."
	peerRecipient := "a peer session ref or `" + tool.ProjectRecipient + "`"
	if ordinary {
		ordinarySchema := tool.CloneSchemaMap(def.Parameters)
		properties := ordinarySchema["properties"].(map[string]any)
		for key, value := range manager["properties"].(map[string]any) {
			if _, present := properties[key]; !present {
				properties[key] = value
			}
		}
		if peers {
			toDescription = "An owned delegate id (`dlg_...`), " + peerRecipient + ", or a canonical source-qualified session ref with input_mode for Manager input."
		}
		properties["to"] = map[string]any{"type": "string", "description": toDescription}
		ordinarySchema["required"] = []string{"to"}
		ordinarySchema["anyOf"] = []any{inputBranch, messageBranch}
		def.Parameters = ordinarySchema
	} else {
		if peers {
			properties := manager["properties"].(map[string]any)
			properties["retryMessageId"] = def.Parameters["properties"].(map[string]any)["retryMessageId"]
			toDescription = peerRecipient + ", or a canonical source-qualified session ref with input_mode for Manager input."
			properties["to"] = map[string]any{"type": "string", "description": toDescription}
			manager["required"] = []string{"to"}
			manager["anyOf"] = []any{inputBranch, messageBranch}
			delete(manager, "oneOf")
		}
		def.Parameters = manager
	}
	return WithStrictOff(def)
}
