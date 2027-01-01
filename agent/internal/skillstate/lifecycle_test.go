package skillstate

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

func TestSkillActivation_PolicyMatrix(t *testing.T) {
	t.Parallel()
	for _, disabled := range []bool{false, true} {
		for _, user := range []bool{false, true} {
			controls := skill.InvocationControls{DisableModelInvocation: disabled, UserInvocable: user}
			for _, authorized := range []bool{false, true} {
				for _, route := range []string{"user_slash", "user_selection", "model_tool", "compaction_reload", "auto_disclosure", "role_preload"} {
					want := route == "role_preload"
					switch route {
					case "user_slash", "user_selection":
						want = user
					case "model_tool", "compaction_reload", "auto_disclosure":
						want = authorized || !disabled
					}
					if got := InvocationAllowed(route, controls, authorized); got != want {
						t.Fatalf("route=%s disabled=%v user=%v auth=%v got=%v", route, disabled, user, authorized, got)
					}
				}
				if InvocationAllowed("client_claim", controls, authorized) {
					t.Fatal("unknown route authorized")
				}
			}
		}
	}
}

func TestRolePreloadInvocation_Shape(t *testing.T) {
	t.Parallel()
	invocation := RolePreloadInvocation("opaque", "skill-op-7")
	if invocation.Name != "opaque" || invocation.Route != "role_preload" ||
		invocation.InvocationID != "skill-op-7" || invocation.AtomicGroupID != "skill-op-7" ||
		invocation.ToolCallID != "" || invocation.ClientMutationID != "" || invocation.Source != nil {
		t.Fatalf("role preload invocation = %+v", invocation)
	}
}

func TestFrozenPreload_SelectionAndProvenance(t *testing.T) {
	t.Parallel()
	item := Prepared{
		Invocation: Invocation{Name: "opaque", Route: "role_preload"},
		Loaded: skill.LoadedSkill{
			Descriptor: skill.Descriptor{
				CatalogName: "opaque",
				Meta: skill.SkillMeta{
					Name:        "opaque-declared",
					Description: "fixture description",
					SkillFile:   "/fixture/opaque/SKILL.md",
				},
			},
			Digest: "file-digest",
		},
		Rendered: skill.RenderedSkill{Content: "  rendered-body-sentinel\n", Digest: "rendered-digest"},
	}
	name, body, metadata, ok := FrozenPreload(item)
	if !ok {
		t.Fatal("non-blank rendered preload was not selected")
	}
	if name != item.Loaded.Descriptor.CatalogName || body != item.Rendered.Content {
		t.Fatalf("preload name/body = %q/%q, want catalog name and exact rendered bytes", name, body)
	}
	want := schema.FrozenSkillPreload{
		Name:           "opaque",
		Description:    "fixture description",
		Source:         "/fixture/opaque/SKILL.md",
		FileDigest:     "file-digest",
		RenderedDigest: "rendered-digest",
	}
	if metadata != want {
		t.Fatalf("preload metadata = %+v, want %+v", metadata, want)
	}
	for _, blank := range []string{"", " \n\t "} {
		blankItem := item
		blankItem.Rendered.Content = blank
		name, body, metadata, ok := FrozenPreload(blankItem)
		if ok || name != "" || body != "" || metadata != (schema.FrozenSkillPreload{}) {
			t.Fatalf("blank rendered content %q froze name=%q body=%q metadata=%+v ok=%v", blank, name, body, metadata, ok)
		}
	}
}

// TestSkillReloadReminder_ConsumingAnEmptyPublicationRetiresNoCancellation: a
// terminal cancellation receipt carries no publication identity. Consuming a
// reminder whose receipt also names none must not sweep those cancellations
// away with it — they are retired on their own schedule.
func TestSkillReloadReminder_ConsumingAnEmptyPublicationRetiresNoCancellation(t *testing.T) {
	t.Parallel()
	var lifecycle schema.SkillLifecycleSnapshot
	lifecycle.PendingHandoffs = []schema.SkillCompactionReceipt{
		{Phase: ReceiptCancelled, Operation: schema.SkillCompactionOperation{Generation: 1}},
		{Phase: receiptDelivered, Operation: schema.SkillCompactionOperation{Generation: 2, Selection: schema.SkillReloadSelection{State: "absent"}}},
	}
	revision := lifecycle.Revision
	ConsumeReminder(&lifecycle, "")
	kept := len(lifecycle.PendingHandoffs)
	bumped := lifecycle.Revision != revision
	if kept != 2 || bumped {
		t.Fatalf("consuming an identity-less reminder kept %d of 2 receipts (revision bumped: %v), want all of them untouched", kept, bumped)
	}
}

func TestSkillReload_RollbackKeepsNewerPublicationAndOperation(t *testing.T) {
	t.Parallel()
	lifecycle := schema.SkillLifecycleSnapshot{Inventory: map[string]schema.SkillInventoryEntry{
		"guide": {Ordinary: &schema.OrdinarySkillActivation{}},
	}}
	for _, id := range []string{"a", "b", "c"} {
		receipts(&lifecycle).record(schema.SkillCompactionReceipt{Phase: receiptDelivered, Operation: schema.SkillCompactionOperation{
			PublicationID: id, Selection: schema.SkillReloadSelection{State: "valid", Names: []string{"guide"}},
		}})
	}
	outcomes := []schema.SkillActivationOutcome{{InvocationID: "a:guide"}, {InvocationID: "c:guide"}}
	admission := AdmitReloads(&lifecycle, outcomes, []schema.SkillDeliveryObligation{{InvocationID: "a:guide"}})
	if admission == nil || len(lifecycle.PendingHandoffs) != 1 || lifecycle.PendingHandoffs[0].Operation.PublicationID != "b" || len(lifecycle.Obligations) != 1 {
		t.Fatalf("admission = %+v", lifecycle)
	}
	newer := &schema.SkillCompactionOperation{Generation: 4}
	lifecycle.PendingCompaction = newer
	receipts(&lifecycle).record(schema.SkillCompactionReceipt{Operation: schema.SkillCompactionOperation{PublicationID: "d"}})
	lifecycle.Obligations = append(lifecycle.Obligations, schema.SkillDeliveryObligation{InvocationID: "d:guide"})
	lifecycle.Revision++
	admission.Rollback(&lifecycle)
	var ids []string
	for _, receipt := range lifecycle.PendingHandoffs {
		ids = append(ids, receipt.Operation.PublicationID)
	}
	if !slices.Equal(ids, []string{"a", "b", "c", "d"}) || lifecycle.PendingCompaction != newer || lifecycle.Revision != 3 || len(lifecycle.Obligations) != 1 || lifecycle.Obligations[0].InvocationID != "d:guide" {
		t.Fatalf("rollback = %+v", lifecycle)
	}
}

func TestSkillDelivery_RollbackCannotOverwriteANewerRevision(t *testing.T) {
	t.Parallel()
	obligation := schema.SkillDeliveryObligation{InvocationID: "a", Identity: schema.SkillContentIdentity{Name: "guide"}}
	lifecycle := schema.SkillLifecycleSnapshot{
		Obligations: []schema.SkillDeliveryObligation{obligation},
		Inventory:   make(map[string]schema.SkillInventoryEntry),
	}
	var commit DeliveryCommit
	commit.PlanDelivery("session", obligation, nil)
	admission := commit.Apply(&lifecycle)
	if admission == nil || len(lifecycle.Obligations) != 0 || lifecycle.Revision != 1 {
		t.Fatalf("admission = %+v", lifecycle)
	}
	lifecycle.Obligations = append(lifecycle.Obligations, schema.SkillDeliveryObligation{InvocationID: "b"})
	lifecycle.Revision++
	admission.Rollback(&lifecycle)
	if commit.Apply(&lifecycle) != nil || len(lifecycle.Obligations) != 1 || lifecycle.Obligations[0].InvocationID != "b" || lifecycle.Revision != 2 {
		t.Fatalf("stale commit or rollback changed the newer revision: %+v", lifecycle)
	}
}

func FuzzSkillContentIdentity(f *testing.F) {
	f.Add("")
	f.Add(`{"name":"guide","source":"/skills/guide/SKILL.md"}`)
	f.Add("\xff\n</skill-context>\n<skill-context>\n{")
	f.Add("\xff\n</skill-context>\n<skill-context>")
	f.Fuzz(func(t *testing.T, body string) {
		const name, source = "guide", "/skills/guide/SKILL.md"
		loaded := skill.LoadedSkill{
			Descriptor: skill.Descriptor{CatalogName: name, Meta: skill.SkillMeta{SkillFile: source}},
			Body:       body,
		}
		rendered := skill.Render(loaded)
		id := schema.SkillContentIdentity{Name: name, Source: source, RenderedDigest: rendered.Digest}
		check := func(msg llm.Message, identity schema.SkillContentIdentity, want bool) {
			t.Helper()
			request := ContentPresent(llm.Request{Messages: []llm.Message{msg}}, identity)
			history := ContentInTurns([]schema.Turn{{Message: msg}}, identity)
			if request != want || history != want {
				t.Fatalf("identity %+v: request=%v history=%v, want %v", identity, request, history, want)
			}
		}
		// A trailing opener in body can consume one newline. Give the
		// prefix its own closing delimiter before the real envelope.
		prefix := "<skill-context>\n" + body + "\n\n</skill-context>\n"
		check(llm.User(prefix+rendered.Content), id, true)
		check(llm.User(rendered.Content[:len(rendered.Content)-1]), id, false)
		result := llm.ToolResult("call", rendered.Content, false)
		check(result, id, true)
		other := id
		other.Name += "-other"
		check(result, other, false)
		other = id
		other.Source += ".other"
		check(result, other, false)
		loaded.Body += "!"
		check(llm.ToolResult("call", skill.Render(loaded).Content, false), id, false)
	})
}
