# Model listing pipeline design (issue #8779)

Status: design for Jesse's ruling, 2026-12-21. Base: `origin/main` `cd083d2024`.
This is a design record; no production code changed. `chatcompletions.ListModels`
and `responses.ListModels` stay as they are until this shape is approved.

All `path:line` citations refer to `cd083d2024`.

## 1. Scope and current state

The data layer is shared already (commit `54fe965df0`, #8784):
`requestutil.ModelListEntry` is the union row both routes decode
(`llm/providers/internal/requestutil/model_list.go:23-73`), with shared
`DecodeListingRows` (`llm/providers/internal/requestutil/listing.go:156-172`),
`ApplyLimitCaps` (`llm/providers/internal/requestutil/model_list.go:75-96`),
`ApplyListedReasoningFacts` (`llm/providers/internal/requestutil/listing.go:115-154`),
`ApplyGatewayFacts` (`llm/providers/internal/requestutil/gateway.go:45-72`),
and `WithQuery` (`llm/providers/internal/requestutil/url.go:5-19`).

Two routes still own full listing ceremonies around that data layer:

- `chatcompletions.Protocol.ListModels` (`llm/providers/chatcompletions/models.go:186-229`)
- `responses.Protocol.ListModels` (`llm/providers/responses/models.go:61-110`)

The contract stays `llm.Protocol.ListModels(ctx, res) ([]registry.Model, error)`
(`llm/registry_shape.go:18-32`); an unsupported `ModelsEndpoint` returns
`llm.ErrModelListingUnsupported` (`llm/registry_shape.go:13-16`).

Out of scope for this pipeline:

- Anthropic's paginated listing (`llm/providers/anthropic/protocol_transport.go:69-109`).
- Google's filtered plus Vertex-paginated listing
  (`llm/providers/google/protocol_transport.go:368-411`,
  `llm/providers/google/vertex_models.go`).
- Override adapters through `llm.LiveModelLister`
  (`llm/client.go:660-667`, `llm/client.go:820-842`).

Those are different wire contracts. This design covers the two
OpenAI-compatible `/v1/models` routes and leaves the other routes and override
seam alone.

## 2. Q1: Concept vocabulary and where differences become data

One fixed pipeline with five stages and a `Policy` value carrying four named
concepts:

```
Source.Fetch -> Decode arms -> RowPolicy -> TransportDecoration (row) -> Price -> Finish
```

TransportDecoration's request half is applied inside `Source.Fetch` when it
builds the listing URL. The pipeline itself contains no route or auth branches;
policy selection is the only place those facts are read.

### 2.1 Listing source

A **listing source** is the `/v1/models` HTTP exchange and the response
envelopes it turns into decoded rows. Both in-scope routes share the same call
shape, owned by the pipeline:

- Reject `res.Transport.ModelsEndpoint == registry.EndpointUnsupported` with
  `llm.ErrModelListingUnsupported` before any work
  (`chatcompletions/models.go:188-190`, `responses/models.go:65-67`).
- GET the URL built by `protocolhttp.URL(res, endpoint)`
  (`llm/providers/internal/protocolhttp/call.go:234-240`) through
  `protocolhttp.Do` (`llm/providers/internal/protocolhttp/exchange.go:36`), with:
  `Operation: "models.list"`, `EndpointFamily: "openai_models"`,
  `Method: http.MethodGet`, `Req: llm.Request{Model: "*", AdapterTimeout: llm.ModelListingTimeout(ctx)}`,
  `Res: res`, `Client: p.Client`
  (`chatcompletions/models.go:191`, `responses/models.go:76`).
- Unmarshal the response body and decode each declared envelope arm
  independently. An envelope decode failure returns `models.list: <error>`
  (`chatcompletions/models.go:194-199`, `responses/models.go:79-85`).

The route-specific data in a source is:

- `Arms`: the JSON array field names to decode, in order, each paired with the
  `RowPolicy` for that arm (`requestutil.DecodeListingRows` keeps healthy rows
  and records the first row decode error).
  - chatcompletions: one arm, `"data"`
    (`chatcompletions/models.go:194-195,207`).
  - responses: two arms, `"data"` then `"models"`, both decoded on every
    response. This is unconditional in the current code, including for
    non-Codex Responses providers (`responses/models.go:79-99`).

There is no plugin or generic source interface. A source is this fixed
OpenAI-compatible GET plus its arms and request decoration.

### 2.2 Row policy

A **row policy** is the rule for one decoded `requestutil.ModelListEntry` from
one arm: how to identify it, whether to admit it, and which advertised facts
become `registry.Model.Caps`. It is data consumed by fixed fact-folding steps.
The four current row policies:

| Policy | Used by | ID | Admission | Fact fold | Image gate | Family/Surface |
| --- | --- | --- | --- | --- | --- | --- |
| `chat-gateway` | chatcompletions, non-Copilot auth | `m.ID` | skip empty `ID` | chat facts | none | yes |
| `chat-copilot` | chatcompletions, Copilot auth | `m.ID` | skip empty `ID`; `rosterDropped`; `rosterRoute` must succeed | chat facts | live-proven only | yes |
| `responses-data` | responses `data[]` arm, all Responses auth | `m.ID` | `registry.IsChatModelID(id)` | responses gateway facts | none | no |
| `responses-models` | responses `models[]` arm, all Responses auth | first of `slug`, `id`, `model` with a non-empty trim (returned as written) | `registry.IsChatModelID(id)` | responses models facts | none | no |

Exact composition, in current call order:

- **Chat facts** (`chatcompletions/models.go:119-133`):
  1. `ApplyLimitCaps(&caps)`
  2. when `len(SupportedParameters) > 0`, set `Tools = advertises("tools")`
     and `Reasoning = advertises("reasoning", "reasoning_effort")`
     (`chatcompletions/models.go:100-113,122-125`)
  3. `Capabilities.Supports.ToolCalls` and `.Reasoning` override those values
     (`chatcompletions/models.go:126-131`)
  4. `ApplyListedReasoningFacts`
  5. `ApplyGatewayFacts`
- **Responses gateway facts** (`responses/models.go:22-33`):
  `ApplyLimitCaps`, `ApplyListedReasoningFacts`, `ApplyGatewayFacts`. This arm
  does not read `SupportedParameters` or `Supports`.
- **Responses models facts** (`responses/models.go:46-59`):
  `ApplyLimitCaps`, `ApplyListedReasoningFacts`,
  `InputModalities = requestutil.DedupStrings(m.InputModalities)`. This arm
  does not call `ApplyGatewayFacts`.
- **Copilot roster admission** (`chatcompletions/models.go:28-85,212-219`):
  drop when `ModelPickerEnabled == false` or `Policy.State` is `disabled`
  case-insensitively trimmed (`rosterDropped`); drop when `rosterRoute` fails
  for an explicitly empty `SupportedEndpoints` list or a list naming only paths
  Evener does not speak.
- **Copilot image gate** (`chatcompletions/models.go:20-26,140-158`): after
  every shared fact fold, if any modality or `Supports.Vision` advertised
  images and the id is `claude-haiku-5.5` (trimmed, case-insensitive), set
  `InputModalities = ["text", "image"]`; every other row becomes explicit
  `["text"]`, never nil.
- **Family and surface** (`chatcompletions/models.go:87-98,168-170`): chat
  derives `Family = strings.TrimSpace(Capabilities.Family)` and
  `Surface = surfaceForFamily(Family)` on every admitted row. Responses leaves
  both empty, as it does today.

The Codex identifier preference is
`responses/models.go:37-44`: the first candidate in `m.Slug`, `m.ID`, `m.Model`
with a non-empty trimmed value is returned as written. The chat-model filter is
`registry.IsChatModelID` (`llm/registry/resolve.go:22-38`). In current
responses code the `models[]` arm decode, chat filter, and identifier
preference are unconditional, while only the `client_version` query is gated
on Codex auth (`responses/models.go:68-75,88-99`).

### 2.3 Transport decoration

**Transport decoration** is the transport-scheme-specific data a listing
applies beyond the common OpenAI-compatible fetch and row facts. It has two
sites because there are two real kinds of transport policy:

1. **Request decoration** (applied in `Source.Fetch`): Codex auth
   (`registry.AuthOAuthOpenAICodex`) adds or replaces `client_version` with
   `res.Transport.CodexClientVersion` on the models endpoint via
   `requestutil.WithQuery` (`responses/models.go:68-75`,
   `llm/providers/internal/requestutil/url.go:5-19`). `WithQuery` skips an
   empty version (leaving the URL untouched), preserves other query values,
   overwrites an existing `client_version`, and a URL parse failure returns
   `models.list: <error>` (`responses/models.go:72-74`).
2. **Row decoration** (applied after row admission): Copilot roster routing
   (`chatcompletions/models.go:60-85,171-182`). The router picks a per-row
   protocol from the row's advertised endpoint list:
   - family contains `claude` and `/v1/messages` is advertised -> Anthropic,
     with `Transport{Endpoint: "/v1/messages", StreamEndpoint: "/v1/messages",
     CountTokensEndpoint: EndpointUnsupported}`;
   - `SupportedEndpoints` absent -> chat fallback;
   - explicitly empty or no Evener-supported path -> no route, row dropped by
     the row policy;
   - `/responses` -> Responses;
   - `/chat/completions` -> Chat.

   Non-Copilot chat rows and all Responses rows get no row decoration:
   `Model.Protocol` stays empty and `Model.Transport` stays nil.

Both transport policies are selected from `res.Transport.Auth`:
`AuthOAuthGitHubCopilot` selects the Copilot roster policy in chatcompletions
(`chatcompletions/models.go:200-204`), and `AuthOAuthOpenAICodex` selects the
Codex request decoration in responses (`responses/models.go:69-75`). The
surrounding auth-driven rules stay unchanged in Phase 1:
`llm/client.go:848-855` forces Copilot instances to list through the Chat
Completions protocol regardless of configured generation protocol, and
`listsThroughConfiguredTransport` (`llm/registry/instances.go:868-878`) makes
Copilot listing resolve the configured transport.

### 2.4 Price

A **price policy** says whether and how a row's decoded `Pricing` fields become
`registry.Caps.Cost`, whose unit is dollars per million tokens
(`llm/registry/types.go:179`).

- `PriceNone`: leave `Cost` nil. Used by the Copilot roster, where advertised
  account prices are not live billed dollars
  (`chatcompletions/models.go:159-167`), and by Responses, which does not set
  `Cost` on either arm today (`responses/models.go:22-33,49-59`).
- `PricePerTokenToPerMillion`: used by non-Copilot chatcompletions. Convert
  `Pricing.Prompt` and `Pricing.Completion` through
  `perTokenCostToPerMillion` (`chatcompletions/models.go:161-167,231-247`):
  trim; reject empty, unparsable, negative, NaN, and Inf; multiply valid values
  by `1e6`; set `Caps.Cost{Input, Output}` only when both prompt and completion
  convert. `"0"` is a valid free price. The stage never drops a row.

### 2.5 Where each route difference becomes data

| Current difference | Current code | Concept and stage | Policy data |
| --- | --- | --- | --- |
| `data[]` envelope only | `chatcompletions/models.go:194-199,207` | listing source arm | `Arms: [{Field:"data", ...}]` |
| `data[]` plus `models[]` envelopes | `responses/models.go:79-99` | listing source arms | `Arms: [{Field:"data"}, {Field:"models"}]` in order |
| Codex `client_version` query | `responses/models.go:68-75` | transport decoration, request | `Request: CodexClientVersion` selected on Codex auth |
| Codex `slug`/`id`/`model` ID preference | `responses/models.go:37-44,95-98` | row policy ID | `ID: SlugThenIDThenModel` on `responses-models` |
| Chat-model filter | `responses/models.go:91,96` | row policy admission | `ChatModelsOnly: true` on both responses row policies |
| Copilot picker/policy drop | `chatcompletions/models.go:28-36,212-215` | row policy admission | `CopilotRoster: true` on `chat-copilot` |
| Copilot endpoint-based routing and unsupported-endpoint drop | `chatcompletions/models.go:42-85,216-218` | row admission plus transport decoration, row | `Row: CopilotRoster` and roster admission |
| Copilot proven-image gate | `chatcompletions/models.go:20-26,140-158` | row policy image gate | `ImageGate: ProvenOnly` on `chat-copilot` |
| Copilot account-price suppression | `chatcompletions/models.go:159-167` | price policy | `Price: PriceNone` on `chat-copilot` |
| `supported_parameters` inference and `Supports` overrides | `chatcompletions/models.go:122-131` | row policy facts | `Facts: ChatFacts` |
| Gateway facts versus row-level modalities | `chatcompletions/models.go:132-133`, `responses/models.go:28-31,57` | row policy facts | `Facts: ChatFacts` / `ResponsesGatewayFacts` / `ResponsesModelsFacts` |
| Per-token pricing to per-million with non-finite guard | `chatcompletions/models.go:161-167,231-247` | price policy | `Price: PricePerTokenToPerMillion` on `chat-gateway` |
| Family/Surface derivation | `chatcompletions/models.go:87-98,168-170` | row policy | `FamilySurface: true` on chat row policies, false on responses |
| Tolerant row decode, zero-row error guard, ID sort | `chatcompletions/models.go:205-225`, `responses/models.go:86-107` | Finish | shared pipeline behavior |

### 2.6 Target shape

Design sketch only, not yet in tree. A new package
`llm/providers/internal/modelslist` (sibling of `protocolhttp` and
`requestutil`) owns the pipeline and policy values. `chatcompletions.ListModels`
and `responses.ListModels` become thin policy selectors behind the existing
`llm.Protocol` methods.

```go
package modelslist

type Policy struct {
    Source    Source
    Transport TransportDecoration
    Price     PricePolicy
}

type Source struct {
    Arms []Arm
}

type Arm struct {
    Field string // "data" or "models"
    Row   RowPolicy
}

type RowPolicy struct {
    ID             IDPolicy        // IDOnly | SlugThenIDThenModel
    ChatModelsOnly bool
    CopilotRoster  bool
    Facts          FactsPolicy     // ChatFacts | ResponsesGatewayFacts | ResponsesModelsFacts
    ImageGate      ImageGatePolicy // None | ProvenOnly
    FamilySurface  bool
}

type TransportDecoration struct {
    Request RequestDecoration // None | CodexClientVersion
    Row     RowRouting        // None | CopilotRoster
}

type PricePolicy int

const (
    PriceNone PricePolicy = iota
    PricePerTokenToPerMillion
)

func ChatPolicy(res registry.Resolved) Policy {
    if res.Transport.Auth == registry.AuthOAuthGitHubCopilot {
        return Policy{
            Source: Source{Arms: []Arm{{Field: "data", Row: chatCopilotRow}}},
            Transport: TransportDecoration{Row: CopilotRoster},
            Price: PriceNone,
        }
    }
    return Policy{
        Source: Source{Arms: []Arm{{Field: "data", Row: chatGatewayRow}}},
        Price:  PricePerTokenToPerMillion,
    }
}

func ResponsesPolicy(res registry.Resolved) Policy {
    p := Policy{
        Source: Source{Arms: []Arm{
            {Field: "data", Row: responsesDataRow},
            {Field: "models", Row: responsesModelsRow},
        }},
        Price: PriceNone,
    }
    if res.Transport.Auth == registry.AuthOAuthOpenAICodex {
        p.Transport.Request = CodexClientVersion
    }
    return p
}
```

The two route entrypoints keep their signatures:

```go
func (p *Protocol) ListModels(ctx context.Context, res registry.Resolved) ([]registry.Model, error) {
    return modelslist.List(ctx, p.Client, res, modelslist.ChatPolicy(res))
}
// responses likewise calls modelslist.List with modelslist.ResponsesPolicy(res).
```

`modelslist.List` runs the fixed stages:

1. unsupported endpoint guard;
2. build URL with request decoration, then `protocolhttp.Do` GET with the common
   call shape;
3. unmarshal the envelope, decode every declared arm with
   `requestutil.DecodeListingRows`, and record each arm's first row decode
   error in arm order;
4. for each decoded row and its arm's `RowPolicy`: derive the ID, apply
   admission filters and any route decision, fold facts, set Family/Surface
   when the policy asks;
5. apply row transport decoration from `TransportDecoration.Row` using that
   route decision;
6. apply `PricePolicy`;
7. Finish: if any arm had a row decode error and zero rows survived admission,
   return `models.list: <first error in arm order>`; otherwise sort rows by ID
   ascending and return them.

For a Copilot row, admission and `TransportDecoration.Row` share one evaluation
of the roster route per row, so the row is admitted and decorated from the same
decision.

## 3. Q3: The transport policies survive as named stages

Yes. The audit's route differences are real for real reasons, and each becomes
an explicit policy value and stage rather than collapsing into shared behavior:

| Named policy | Selected by | Survives as | What it preserves |
| --- | --- | --- | --- |
| Copilot roster policy | `res.Transport.Auth == AuthOAuthGitHubCopilot` (`chatcompletions/models.go:204`; outer protocol forcing at `llm/client.go:848-855`) | `chat-copilot` row policy, `TransportDecoration.Row = CopilotRoster`, `Price = PriceNone` | picker/policy filtering; endpoint-based per-row protocol routing and Anthropic `/v1/messages` transport decoration; live-proven image gate; account-price suppression; Family/Surface derivation |
| Codex transport policy | `res.Transport.Auth == AuthOAuthOpenAICodex` (`responses/models.go:69-75`) | request decoration `CodexClientVersion` on the Responses source, plus the responses arm row policies | `client_version` query replacement; `models[]` arm; chat-model filter; `slug`/`id`/`model` ID preference; row-level `input_modalities`; default reasoning effort; Codex reasoning ladder normalization |
| Copilot generation routing in `client.listLive` | `res.Transport.Auth == AuthOAuthGitHubCopilot` (`llm/client.go:848-855`) | unchanged outer selector in Phase 1; becomes policy selection if Phase 2 centralizes it | Copilot instances list through the Chat Completions roster parser even when their configured generation protocol is Responses or Messages |
| Copilot configured-transport listing | `listsThroughConfiguredTransport` (`llm/registry/instances.go:868-878`, `llm/registry/resolve.go:823-828`) | unchanged registry selector | roster fetch uses the configured provider transport, never a default row's Messages path |

Two behavior-preservation notes for the implementation:

- The Responses route decodes both `data[]` and `models[]` regardless of auth
  (`responses/models.go:88-99`). Only `client_version` is Codex-auth-gated.
  Keep that split: both arms belong to every Responses policy; only request
  decoration depends on Codex auth.
- Responses rows currently leave `Family`, `Surface`, `Protocol`, and
  `Transport` empty, and carry no `Cost`. Those fields are applied by
  `Registry.applyLive` only when non-empty (`llm/registry/resolve.go:1522-1559`),
  so setting Family/Surface (or cost) on Responses rows in the unified pipeline
  would change resolution for every catalog model those rows overlay. The row
  and price policies above deliberately keep them unset.

## 4. Q2: Consumer inventory

`llm.Protocol.ListModels` has exactly one production caller:
`Client.listLive` (`llm/client.go:861`). Every other consumer enters through
`Client.ListLive`, `Client.Models`, or the registry state those methods write
(`ApplyLiveListing`). The inventory below lists every production consumer and
what it observes. The design keeps `Client.Models`, `Client.ListLive`,
`Client.ListModels`'s interface, and `registry.Model` unchanged, so none of
these consumers needs code changes in Phase 1.

### 4.1 Protocol dispatch and the client funnel

| Consumer | Location | What it calls / observes |
| --- | --- | --- |
| `llm.Protocol.ListModels` contract | `llm/registry_shape.go:13-16,28-29` | `[]registry.Model`; `ErrModelListingUnsupported` when `ModelsEndpoint == "-"`; only production caller is `Client.listLive` |
| `Client.listLive` | `llm/client.go:812-871` | wraps ctx timeout policy (`:813-814`), normalizes instance (`:815`), handles overrides before the protocol seam (`:820-842`), resolves instance/transport via `ResolveInstanceListing` (`:843`), binds scoped authenticator (`:847`), forces Copilot listing protocol to Chat (`:848-855`), dispatches `p.ListModels` (`:861`), maps `ErrModelListingUnsupported` to `(nil, false, nil)` (`:863-865`), rewrites other errors via `RewriteErrorProvider` (`:866-867`). Observes raw rows, `live` bool, errors. |
| `Client.ListLive` | `llm/client.go:800-808` | raw `[]registry.Model` plus `ok` bool; never writes the registry. Used by the hub live prefetch. |
| `Client.Models` | `llm/client.go:673-723` | normalizes name (`:679`), computes `authoritative := !isOverride && LiveListingAuthoritative(instance)` (`:680`), calls `listLive` (`:681`); on error non-override returns static fallback listing (`Live:false`, `Usable:false`) plus the original error (`:682-691`); override success builds standalone rows and `Live:true`/`Usable:len>0` (`:692-697`); unsupported endpoint (`!live`) returns fallback (`:698-699`); unusable live result writes empty `LiveListing{Authoritative:authoritative}` when registry exists (`:701-704`), authoritative returns `Live:true` empty (`:705-708`), non-authoritative returns fallback with `Live:true` (`:710`); no-registry authoritative returns standalone rows with `Usable:true` (`:712-715`); otherwise `ApplyLiveListing(instance, LiveListing{Rows:rows, Authoritative:authoritative})` (`:721`) then `resolveListing` (`:722`). Observes `ModelListing{Live, Usable, Models}`. |
| `Client.LiveListingUsable` | `llm/client.go:729-755` | Filters listing rows for usability: skips non-chat IDs and hidden rows (`:731-734`); resolves each candidate at facts depth (`ResolveLiveCandidateListing`, `:735`); on `ErrModelDisabled` continues (`:736-738`); for a live-only row usable when `Tools` is nil or true (`:739-745`); skips static hidden rows (`:747-749`); usable when live `Tools` is nil/true or static `Tools` provenance is config-authored (`:750-752`). |
| `Client.ListingProvesUnavailable` | `llm/client.go:761-770` | true only for `listing.Live && !listing.Usable`, non-override, `LiveListingAuthoritative(instance)`. |
| `Client.resolveListing` / fallback helpers | `llm/client.go:879-905` | `resolveListing` calls `Registry.ListedModels` and returns `Live:true, Usable:true` (`:879-885`); `resolveFallbackListing` uses `FallbackModelIDs` with `Registry.ResolveFallbackListing` (`:887-890`); `resolveListingIDs` filters `ModelVisible` and returns the `live`/`usable` flags passed by the caller (`:892-905`). |
| `Client.standaloneRows` | `llm/client.go:917-931` | for overrides/no-registry rows: drops non-chat, `Hidden`, and live `Tools == false`; sorts by model ID. |
| `llm.LiveModelLister` overrides | `llm/client.go:660-667,820-842` | optional override seam for adapters; bypasses `Protocol.ListModels` and keeps its rows out of the registry. Unchanged. |
| Listing timeouts | `llm/models_timeout.go:8-35`; `llm/providers/internal/protocolhttp/exchange.go:36` | `LiveModelListTimeout` is 8s for callers; `WithModelListingTimeout` carries the adapter timeout policy into `protocolhttp.Do`; every consumer relies on the pipeline passing `llm.ModelListingTimeout(ctx)`. |
| Listing transport resolution | `llm/registry/resolve.go:818-836`; `llm/registry/instances.go:868-878` | `ResolveInstanceListing` gives the listing its transport/protocol/credential; Copilot instances always resolve the configured transport (`listsThroughConfiguredTransport`). Used by `Client.listLive` (`llm/client.go:843`), CLI `applyLiveListing` (`cmd/evener/models.go:175`), probe (`cmd/evener/providers.go:227`), and hub identity (`cmd/evener-hub/internal/hubcore/registry.go:320`). |

### 4.2 ApplyLive merge and registry views

| Consumer | Location | What it observes / behavior to preserve |
| --- | --- | --- |
| `Registry.ApplyLive` / `ApplyLiveListing` | `llm/registry/resolve.go:214-238` | replaces the instance's stored `LiveListing`; drops non-chat IDs (`!IsChatModelID`) and `Hidden` rows (`:226-230`); stores per-id `liveFacts` (`:230`); stores `Authoritative` verdict (`:225`). |
| `liveFacts` whitelist | `llm/registry/resolve.go:191-211` | keeps only `Tools`, `InputModalities`, `ContextWindow`, `MaxInputTokens`, `MaxOutputTokens`, `EffortValues`, `Cost`, `Reasoning`, `DefaultEffort`, `ReasoningControls`, `ThinkingFormat`, `MaxTokensField`, `EffortParameterUnsupported`, plus `Protocol`, `Surface`, `Family`, cloned `Transport`, and a true `ThinkingAlwaysOn`. `WireID` is set to the row ID. Fields a route never emits stay nil and do not override catalog data. |
| `Registry.SnapshotLive` / `LiveListingFor` / `LiveModels` / `ForgetLive` | `llm/registry/resolve.go:244-293` | cached listing views sorted by id; `SnapshotLive` carries listings across registry reload; `ForgetLive` drops one instance's cached rows. |
| `Registry.LiveListingAuthoritative` | `llm/registry/resolve.go:304-325` | authority follows the listing transport (configured transport or Copilot auth): `listsThroughConfiguredTransport` returns true, else listing transport auth is Copilot. Consumers: `Client.Models` (`:680,703-713`), `ListingProvesUnavailable` (`llm/client.go:769`), hub prefetch (`cmd/evener-hub/app_live_prefetch.go:44,58-66`), credential test (`cmd/evener-hub/app_credentials.go:236`), profile cheap model (`agent/provider/profile.go:461-470`), and `modelIDsFromMap` (`llm/registry/resolve.go:2373-2398`). |
| `Client.liveRosterLists` (alternative-instance check) | `llm/client.go:220-276` | called from `AlternativeInstancesForModel` (`:223`); reads `LiveListingFor(instance)` rows (`:253-256`) and resolved visible rows from `resolveListing` (`:257-265`) to decide whether an authoritative roster serves a model. |
| `Registry.codexValidRowIDs` (Codex refusal message) | `llm/registry/resolve.go:441-455,1013` | merges exact catalog rows with cached `LiveModels(rec.name)` ids for the `ErrCodexModelNotListed` valid-id list. |
| `Registry.applyLive` merge | `llm/registry/resolve.go:1510-1560` | overlays live row onto resolved record: non-empty `Protocol` replaces protocol and clears the old protocol transport (`:1522-1530`); `Transport` merges non-empty fields (`:1531-1539`); caps merge (`:1547`); non-empty `Surface` and `Family` override catalog (`:1552-1559`). |
| `Registry.ListedModels` / `ModelVisible` / `LiveSaysNoTools` | `llm/registry/resolve.go:2281-2312` | visible rows: drop hidden rows and rows whose live layer set `Tools=false`; `ListedModels` resolves by `modelIDsFromMap` and sorts by id. |
| `Registry.modelIDsFromMap` / `LiveListingFor` authority | `llm/registry/resolve.go:2373-2398` | authoritative roster exposes only live ids (hiding snapshot/curated rows); non-authoritative live rows add overlay/config rows; without live rows exact catalog rows are the fallback. |
| `Registry.FallbackModelIDs` / `ResolveFallbackListing` | `llm/registry/resolve.go:486-488,2344-2350` | exact non-live rows for fallback listings when the endpoint is unsupported, fails, or is unusable non-authoritative. |
| `Registry.InstanceModels` / `ResolveInstanceModelFacts` | `llm/registry/resolve.go:871-886,2072-2117` | cached instance inventory (uses `liveListingState`, `modelIDsFromMap`, and live lookup) and facts-depth row resolve. Consumed by hub `instanceModels` (`cmd/evener-hub/app_instances.go:3128-3150`) and model detail (`cmd/evener-hub/app_instances_models.go:53-99`). |
| `Registry.CatalogModelIDs` / route credential scan | `llm/registry/resolve.go:2352-2362,697-714` | reads `LiveListingFor` to include cached live rows in curated-provider listings (`CatalogModelIDs`, used by `evener models list --all`) and to scan a live row's transport when judging credential-bearing routes. |
| `Profile.curatedCheapModelAbsent` | `agent/provider/profile.go:455-471` | reads `LiveListingFor(id)`: for an authoritative roster that omits the curated cheap model, `CheapModel()` falls back to the session model (`:445-453`). |

### 4.3 Consumers of raw live rows (`ListLive`)

| Consumer | Location | What it observes / behavior to preserve |
| --- | --- | --- |
| Hub live prefetch and manual refresh | `cmd/evener-hub/app_live_prefetch.go:27-68,101-116` | `fetchInstanceLiveWith` calls `client.ListLive` under `llm.LiveModelListTimeout` and computes `client.LiveListingUsable(name, rows)` (`:108-116`). `fetchInstanceLive` skips command-credentialed instances (`:38-43`), begins/settles a credential probe (`:31,52`), pairs a fetch token + registry snapshot with `BeginLiveFetchReg` (`:34`), binds scoped OAuth auth (`:50`), publishes failure as non-authoritative empty rows (`ReapplyLive(tok, name, id, nil)`, `:53-60`), unusable result as `LiveListing{Authoritative: authoritative}` (`:62-65`), usable result as `LiveListing{Rows: rows, Authoritative: authoritative}` (`:66`). Observes raw rows, `live`, `usable`, errors. |
| Hub startup prefetch / change detection | `cmd/evener-hub/app_live_prefetch.go:124-197` | `prefetchAllLiveModels` fetches each visible instance concurrently; `visibleModelFacts` serializes `InstanceModels` + `LiveModels` before/after (`:124-138`); broadcasts only when facts change; `startLiveModelsPrefetch` runs once at startup, never polls (`:187-197`). |
| Hub `RefreshModels` RPC | `cmd/evener-hub/app_instances.go:3152-3174` | one-instance refresh calls `fetchInstanceLive` and reports its error; failed fetch keeps catalog rows and toasts; no file write. |
| Hub registry reload carry | `cmd/evener-hub/internal/hubcore/registry.go:170-208,266-292` | `Reload` re-applies last-good snapshots whose instance identity still matches (`:180-195`), snapshots live listings into `lastGoodLive` (`:196-201`), prunes stale identities (`:202-205`); `carryLive` copies old `SnapshotLive` listings onto the fresh registry only when identity and incarnation survive (`:266-292`). |
| Hub token/identity-validated publish | `cmd/evener-hub/internal/hubcore/registry.go:294-340,602-712` | `instanceIdentity` fingerprints provider, protocol, base URL, `ModelsEndpoint` and `CodexClientVersion`, auth scheme, credential source, and auth material (`:310-340`); `BeginLiveFetchReg` pairs token with snapshot and identity (`:602-628`); `ReapplyLive`/`ReapplyLiveListing` reject stale token, changed identity, or replaced incarnation (`:630-699`); `noteLive` records last-good rows/authority (`:701-712`); publish calls `ApplyLiveListing` and bumps generation (`:693-695`). |

Catalog refresh `registry.Refresh` (`llm/registry/refresh.go:125-195`) fetches
models.dev and is not a consumer of `/v1/models` listing.

### 4.4 Consumers of `Client.Models` (hub picker, standalone listings, checks, agent)

| Consumer | Location | What it observes / behavior to preserve |
| --- | --- | --- |
| Hub live model picker | `cmd/evener-hub/app_models.go:640-719` | `fetchLiveModels` iterates visible instances: command-credentialed instances use cached `InstanceModels` + `ResolveInstanceModelFacts` + `ModelVisible` without a live fetch (`:667-690`); others call `client.Models` under scoped OAuth auth and `LiveModelListTimeout` (`:696-699`), settle credential probes with the returned listing/error (`:700-703`), map `listing.Models` to descriptors (`:703-705`), sort and cache by holder generation + TTL (`:707-717`). It uses `listing.Models`; `Live`/`Usable` only reach the probe settlement. |
| Hub model-list RPC path | `cmd/evener-hub/app_models.go:39-65,97-149,181-381,490-514` | `hubModelList` is the single server entry for `ModelList` RPCs: dispatches foreign harness sources, the evener launch contract (cached per working dir and generation; `evenerLaunchModelList` invokes `launch-check --models` through the spawner), local source, then `cfg.LiveModels` (`fetchLiveModels`) fallback (`:97-149`); attaches disabled filtering, recent models, display names, sorting (`:44-64,545-617`). `fetchLaunchModels` caches launch contract responses (`:174-381`); `validateEvenerLaunchModel` checks contracts (`:419-466`). |
| Hub credential test | `cmd/evener-hub/app_credentials.go:169-240` | `runCredentialTest` builds the launch client, calls `client.Models` under `credentialTestTimeout` (`:214-216`), settles the credential probe (`:226`), maps errors through `classifyCredentialTestError` (`:242-250`), returns `unsupported` when `!listing.Live` (`:233-235`) or when `!listing.Usable && LiveListingAuthoritative` (`:236-238`), else success (`:239`). Does not read `listing.Models`. |
| Daemon AppWire `model/list` | `cmd/evener/serve_wiring.go:149`; `cmdutil/cmdutil.go:194-248`; `server/appwire_jobs_models.go:71-85`; `cmd/evener-hub/internal/appsource/local_daemon.go:1566-1578` | `serve_wiring` sets `cmdutil.ListModelsFunc(client, profile.ID())`; it calls `client.Models(ctx, instance)` (`cmdutil.go:198`) and maps resolved models to `appwire.ModelDescriptor` (`:202-206,211-248`); `handleAppModelList` returns descriptors; `LocalDaemonSource.ListModels` forwards the RPC to the local daemon. Observes `Models` and errors only. |
| Hub launch check consumer (`evener launch-check --models`) | `cmd/evener/internal/launchcheck/launchcheck.go:53-115,144-218,220-269` | `launchCheckModelsWithClient` lists visible instances concurrently under `LiveModelListTimeout`: command-credentialed instances resolve cached facts without minting (`:157-180`), others call `client.Models` (`:182-196`); marks `InstanceDefault` when `listing.Usable` and default model matches (`:193-194`); maps failures to `ModelListDiagnostic` (`:186-189,236-269`). Output feeds the hub's launch contract. |
| Launch check model validation | `cmd/evener/internal/launchcheck/launchcheck.go:323-389` | command-credentialed instances validate structurally (`:330-350`); others call `client.Models` (`:364`), use `ListingProvesUnavailable` (`:365-369`), fail open on `err`/`!Usable` (`:370-374`), check exact ID membership in `listing.Models` (`:375-379`), re-resolve after the listing was applied (`:380-386`). |
| `evener models list` / `inspect` | `cmd/evener/models.go:58-164,166-182,250-317` | `models list --provider` and `models inspect` call `applyLiveListing` (`:99-104,271-274`), which checks instance credential presence via `ResolveInstanceListing` and calls `cmdutil.NewRegistryClient(r, "").Models(ctx, instance)` under `providerNetworkTimeout` (`:171-182`), reporting `listing.Live && listing.Usable`. Rows/provenance then come from the merged registry. `models refresh` (`:319-347`) is the models.dev catalog only. |
| `evener providers list --check` | `cmd/evener/providers.go:85-139,165-180` | `liveColumn` calls `client.Models` under `providerNetworkTimeout`: error text, `registry-only (<n> models)` when `!Live`, `ok (<n> models)` otherwise. |
| `evener providers probe` | `cmd/evener/providers.go:219-277` | `probeInstance` resolves instance listing, builds probe model; `listProbeModels` skips when `ModelsEndpoint == "-"`, calls `client.Models` (`:266`), prints error or discovered ids and returns ids for default-model selection (`:232-239`). |
| Launch initial profile (`run`/`serve`) | `cmd/evener/serve.go:1404-1500,1502-1525`; callers `cmd/evener/run.go:402,473,523` | `resolveInitialProfile` for an authoritative instance calls `client.Models` once under `LiveModelListTimeout` (`:1449-1452`); listing read failure errors fresh launches and falls back to the saved profile on resume (`:1453-1468`); strict roster membership uses `listing.Usable` + `listingHasModel` (`:1473-1478`) and primes `StartupModelListing` (`:1479`). Non-authoritative Codex refusals catch `ErrCodexModelNotListed` and call `client.Models` (`:1481-1499`) to prime the roster. |
| Agent startup, restore, model switch, delegate/subagent | `agent/live_model_metadata.go:14-156`; `agent/session_init.go:483,1484,1489`; `agent/session_set_model.go:78-187`; `agent/subagent_model_selection.go:66-80,111-163`; `agent/session.go:2534,2803,2983-3019`; `agent/session_singlecall.go:70-83` | `fillLiveModelMetadata` calls `client.Models` once (`live_model_metadata.go:62`), then overlays `client.Resolve(instance/model)` onto the profile (`:66-68`). Startup validation (`:82-96`), restore reuse of a usable `StartupModelListing` (`:101-132`), and model-switch target resolution (`session_set_model.go:97-143`) reuse the same listing for metadata and membership. Membership (`session_set_model.go:155-176`) uses `CanServe`, `ListingProvesUnavailable`, fail-open `!Usable`, and `liveModelFor` (`live_model_metadata.go:136-156`: exact, trimmed, then case-insensitive id match); misses report available ids and alternative instances (`session_set_model.go:178-187`). `Session.SetModel` (`session.go:2534,2803`) and single-call model routing (`session_singlecall.go:78`) call `resolveModelSwitchTarget`; it also runs for explicit subagent overrides (`subagent_model_selection.go:118`) and plugin-agent fallback overrides (`:66-79`). Listing errors fail open on switch/plugin/subagent paths (`session_set_model.go:127-138`, `subagent_model_selection.go:151-153`); `resolvePluginAgentModel` calls `client.Models` under a 2s budget (`subagent_model_selection.go:147-158`). `primeCodexRoster` calls `client.Models` under `LiveModelListTimeout` when a target Codex id misses the bundled roster (`session.go:3009-3018`). |
| Agent startup model availability snapshot | `agent/session_init.go:794-830`; `agent/internal/modelavailability/modelavailability.go:84-200`; `agent/session_tools_model_list.go:13-39` | `captureModelAvailability` reuses the startup listing for the session's own instance (`:807-809`), calls `client.Models` with the adapter timeout for other providers (`:810-812`), extracts `listing.Models` IDs (`:816-820`), freezes them into `modelavailability.Snapshot` with per-provider success/empty/failure/timeout/limited statuses (`modelavailability.go:134-199`). The `model_list` tool pages the snapshot (`session_tools_model_list.go:30`). |

## 5. Behavior invariants the implementation must keep

- **Fetch contract**: same `protocolhttp.Do` call shape, `Operation`,
  `EndpointFamily`, `Model: "*"`, `ModelListingTimeout(ctx)`, auth/header
  preparation, API-attempt logging, redirect policy, and timeout ownership.
  Preserve `TestListModelsDefaultIdle`
  (`llm/providers/chatcompletions/models_idle_test.go:18-45`) and timeout tests
  (`llm/models_timeout_test.go`).
- **Errors**: `ErrModelListingUnsupported` on `ModelsEndpoint == "-"`; envelope
  decode errors wrapped as `models.list: <error>`; per-row decode errors
  isolate bad rows and only fail the listing when zero rows survive after
  admission, wrapping the first error in arm order; malformed Codex query URL
  returns `models.list: <error>`.
- **Row shape**: exact fields and precedence listed in §2.2; empty IDs and
  chat-only filters per policy; Copilot admission/route/image/cost rules;
  responses ID preference and per-arm fact folds; Family/Surface only on chat
  policies; no Cost on Responses rows; final slice sorted by model ID ascending
  (no dedup change).
- **ApplyLive / consumers**: keep `Live`, `Usable`, `Models`, and `Authoritative`
  semantics in `Client.Models`, `LiveListingUsable`, `ListingProvesUnavailable`,
  `standaloneRows`, `ApplyLiveListing`, `liveFacts`, `applyLive`,
  `ListedModels`, and `modelIDsFromMap` identical. Keep the 8s
  `LiveModelListTimeout` and agent 2s enumeration budgets untouched. Keep
  `chatcompletions`/`responses` protocol IDs and registration unchanged.
- **Out of scope**: do not touch Anthropic/Google listing, `LiveModelLister`
  overrides, the Copilot protocol detour in `llm/client.go:848-855`, or the
  `listsThroughConfiguredTransport` registry rule in Phase 1.

## 6. Migration plan

1. **Phase 0 (this record)**: get ruling on vocabulary, policy table, and
   consumer inventory. No code changes; both routes stay as they are.
2. **Phase 1 (implement behind the interface)**:
   - Add `llm/providers/internal/modelslist` with the fixed pipeline and the
     policy model from §2.6 (four row-policy values, two transport policies,
     two price policies) plus the shared fetch/decode/finish stages.
   - Add characterization tests derived from the invariants in §5 before
     switching either route: table tests covering both routes' admission,
     facts, transport/price, error, and ordering behavior, including payloads
     with both response arms and mixed decode errors.
   - Switch `chatcompletions.ListModels` to
     `modelslist.List(ctx, p.Client, res, modelslist.ChatPolicy(res))`; run
     `llm/providers/chatcompletions` tests and the client/registry tests.
   - Switch `responses.ListModels` to
     `modelslist.List(ctx, p.Client, res, modelslist.ResponsesPolicy(res))`;
     run `llm/providers/responses` tests and the client/registry tests.
   - No consumer edits. Verify each consumer group with its existing tests:
     - protocol/transport/timeout: `llm/providers/chatcompletions/models_test.go`,
       `models_idle_test.go`, `llm/providers/responses/models_test.go`,
       `llm/providers/internal/requestutil/{model_list,listing,gateway}_test.go`,
       `llm/client_registry_test.go`, `llm/live_listing_transport_test.go`,
       `llm/models_timeout_test.go`, `llm/provider_operations_apilog_test.go`,
       `llm/registry/instance_listing_transport_test.go`;
     - hub prefetch/picker/credential/refresh:
       `cmd/evener-hub/app_live_prefetch_test.go`,
       `cmd/evener-hub/app_models_test.go`,
       `cmd/evener-hub/app_models_refresh_test.go`,
       `cmd/evener-hub/app_rpc_model_list_test.go`,
       `cmd/evener-hub/app_codex_live_roster_test.go`;
     - standalone CLI/daemon/probe:
       `cmd/evener/models_test.go`, `models_live_listing_test.go`,
       `models_live_test.go`, `providers_test.go`,
       `cmdutil/cov_rp_listmodels_test.go`;
     - launch check / initial profile:
       `cmd/evener/internal/launchcheck/authoritative_roster_test.go`,
       `codex_live_roster_test.go`, `launchcheck_test.go`,
       `cmd/evener/serve_model_hint_test.go`;
     - agent/session/delegate:
       `agent/session_live_model_metadata_test.go`,
       `agent/session_set_model_live_roster_test.go`,
       `agent/session_set_model_test.go`,
       `agent/subagent_model_selection_test.go`,
       `agent/session_set_model_queue_test.go`,
       `agent/session_model_availability_test.go`.
3. **Phase 2 (optional, only if ruled)**: centralize the Copilot listing
   protocol choice in `llm.Client.listLive` in terms of the same policy
   selection, replacing the special case at `llm/client.go:848-855`. Until then
   that line remains the outer selector and Phase 1's policy behavior is
   identical.
4. **Rollback**: Phase 1 can switch chatcompletions and responses in separate
   commits; each switch is reverted independently while the other route keeps
   its current implementation. No consumer or persisted format changes are
   involved.

## 7. Decisions for Jesse

- Approve the vocabulary and policy model in §2 (`Source`, the four
  `RowPolicy` values, `TransportDecoration` request/row halves, `PricePolicy`)
  and the package location `llm/providers/internal/modelslist`.
- Confirm that preserving the current Responses omissions (no `Cost`, no
  Family/Surface, no `SupportedParameters` inference) is required as part of
  "keep each route's behavior"; the design keeps them as policy data. If any of
  those should intentionally change, that belongs in a separate behavior PR
  after this information.
- Say whether Phase 2 (moving Copilot listing protocol selection out of
  `llm/client.go:848-855`) is in scope, or whether Phase 1 stops at the shared
  pipeline behind both existing `Protocol.ListModels` methods.
