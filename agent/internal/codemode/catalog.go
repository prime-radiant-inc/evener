package codemode

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode"

	"primeradiant.com/evener/agent/internal/runetrim"
)

const (
	// MaxDescribeBytes caps the TypeScript .d.ts signature returned by
	// tools.describe(name) at 16 KiB.
	MaxDescribeBytes = 16 << 10

	defaultSearchLimit         = 8
	maxSearchLimit             = 50
	maxSchemaDepth             = 8
	maxCatalogListSummaryRunes = 120
)

// ErrToolNotFound is returned when Catalog.Describe cannot resolve a tool name.
var ErrToolNotFound = errors.New("codemode: tool not found in catalog")

// CatalogEntry describes one code-callable tool registered in the live session
// registry.
type CatalogEntry struct {
	CanonicalName  string         `json:"canonical_name,omitempty"`
	WireName       string         `json:"wire_name,omitempty"`
	NormalizedName string         `json:"name"`
	Namespace      string         `json:"namespace,omitempty"`
	Summary        string         `json:"summary"`
	ReadOnly       bool           `json:"readOnly"` //nolint:tagliatelle // JS tools.list() API contract is camelCase
	Parameters     map[string]any `json:"-"`
}

// CatalogListItem is the compact projection returned by tools.list() and
// tools.search().
type CatalogListItem struct {
	Name     string  `json:"name"`
	Summary  string  `json:"summary"`
	ReadOnly bool    `json:"readOnly"` //nolint:tagliatelle // JS tools.list()/tools.search() API contract is camelCase
	Score    float64 `json:"score,omitempty"`
}

// NormalizeToolName maps a provider-visible tool name to a valid JavaScript
// identifier for tools.<name>(args) access.
func NormalizeToolName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i, r := range trimmed {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '$'
		if i == 0 && r >= '0' && r <= '9' {
			b.WriteByte('_')
		}
		if valid {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

type indexedCatalogEntry struct {
	entry          CatalogEntry
	compactSummary string
	termFreq       map[string]float64
	docLen         float64
	namespaceLC    string
}

// Catalog indexes live code-callable tools for deterministic tools.list(),
// BM25 tools.search(), and <= 16 KiB JSON-Schema-to-.d.ts tools.describe().
type Catalog struct {
	entries []indexedCatalogEntry
	byName  map[string]int
	df      map[string]int
	avgLen  float64
}

// NewCatalog builds an immutable Catalog sorted deterministically by
// NormalizedName.
func NewCatalog(entries []CatalogEntry) *Catalog {
	cloned := make([]CatalogEntry, 0, len(entries))
	for _, e := range entries {
		norm := e.NormalizedName
		if norm == "" {
			if e.WireName != "" {
				norm = NormalizeToolName(e.WireName)
			} else {
				norm = NormalizeToolName(e.CanonicalName)
			}
		}
		if norm == "" {
			continue
		}
		e.NormalizedName = norm
		if e.CanonicalName == "" {
			e.CanonicalName = norm
		}
		if e.WireName == "" {
			e.WireName = e.CanonicalName
		}
		if e.Namespace == "" {
			e.Namespace = inferNamespace(norm)
		}
		cloned = append(cloned, e)
	}
	slices.SortFunc(cloned, func(a, b CatalogEntry) int {
		if c := cmp.Compare(a.NormalizedName, b.NormalizedName); c != 0 {
			return c
		}
		return cmp.Compare(a.CanonicalName, b.CanonicalName)
	})

	cat := &Catalog{
		entries: make([]indexedCatalogEntry, len(cloned)),
		byName:  make(map[string]int, len(cloned)*3),
		df:      make(map[string]int),
	}

	var totalLen float64
	for i, e := range cloned {
		tf := buildWeightedTermFreq(e)
		docLen := 0.0
		for term, weight := range tf {
			docLen += weight
			cat.df[term]++
		}
		totalLen += docLen
		cat.entries[i] = indexedCatalogEntry{
			entry:          e,
			compactSummary: compactCatalogSummary(e.Summary),
			termFreq:       tf,
			docLen:         docLen,
			namespaceLC:    strings.ToLower(strings.TrimSpace(e.Namespace)),
		}
		if _, exists := cat.byName[e.NormalizedName]; !exists {
			cat.byName[e.NormalizedName] = i
		}
		if e.WireName != "" {
			if _, exists := cat.byName[e.WireName]; !exists {
				cat.byName[e.WireName] = i
			}
		}
		if e.CanonicalName != "" {
			if _, exists := cat.byName[e.CanonicalName]; !exists {
				cat.byName[e.CanonicalName] = i
			}
		}
	}
	if len(cat.entries) > 0 {
		cat.avgLen = totalLen / float64(len(cat.entries))
	}
	if cat.avgLen <= 0 {
		cat.avgLen = 1
	}
	return cat
}

// Resolve looks up a CatalogEntry by normalized, wire, or canonical name.
func (c *Catalog) Resolve(name string) (CatalogEntry, bool) {
	if c == nil {
		return CatalogEntry{}, false
	}
	key := strings.TrimSpace(name)
	if idx, ok := c.byName[key]; ok {
		return c.entries[idx].entry, true
	}
	if norm := NormalizeToolName(key); norm != key {
		if idx, ok := c.byName[norm]; ok {
			return c.entries[idx].entry, true
		}
	}
	return CatalogEntry{}, false
}

// List returns every catalog entry sorted by NormalizedName.
func (c *Catalog) List() []CatalogListItem {
	if c == nil || len(c.entries) == 0 {
		return []CatalogListItem{}
	}
	out := make([]CatalogListItem, len(c.entries))
	for i, item := range c.entries {
		out[i] = CatalogListItem{
			Name:     item.entry.NormalizedName,
			Summary:  item.compactSummary,
			ReadOnly: item.entry.ReadOnly,
		}
	}
	return out
}

// Search ranks catalog entries deterministically using BM25 over tool names,
// parameter names, and summaries, optionally filtered by namespace.
func (c *Catalog) Search(query string, limit int, namespace string) []CatalogListItem {
	if c == nil || len(c.entries) == 0 {
		return []CatalogListItem{}
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	nsFilter := strings.ToLower(strings.TrimSpace(namespace))
	normNSFilter := strings.ToLower(NormalizeToolName(nsFilter))
	matchesNS := func(item indexedCatalogEntry) bool {
		if nsFilter == "" {
			return true
		}
		if item.namespaceLC != "" {
			return item.namespaceLC == nsFilter || (normNSFilter != "" && strings.ToLower(NormalizeToolName(item.entry.Namespace)) == normNSFilter)
		}
		nameLC := strings.ToLower(item.entry.NormalizedName)
		return strings.HasPrefix(nameLC, nsFilter+"__") ||
			(normNSFilter != "" && strings.HasPrefix(nameLC, normNSFilter+"__")) ||
			strings.HasPrefix(nameLC, "mcp__"+nsFilter+"__") ||
			(normNSFilter != "" && strings.HasPrefix(nameLC, "mcp__"+normNSFilter+"__"))
	}

	qTokens := tokenize(query)
	if len(qTokens) == 0 {
		out := make([]CatalogListItem, 0, min(limit, len(c.entries)))
		for _, item := range c.entries {
			if !matchesNS(item) {
				continue
			}
			out = append(out, CatalogListItem{
				Name:     item.entry.NormalizedName,
				Summary:  item.compactSummary,
				ReadOnly: item.entry.ReadOnly,
			})
			if len(out) >= limit {
				break
			}
		}
		return out
	}

	// Deduplicate query terms while preserving deterministic order.
	seen := make(map[string]struct{}, len(qTokens))
	uniqueQ := make([]string, 0, len(qTokens))
	for _, tok := range qTokens {
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		uniqueQ = append(uniqueQ, tok)
	}

	const (
		bm25K1 = 1.5
		bm25B  = 0.75
	)
	nDocs := float64(len(c.entries))
	queryIDFs := make([]float64, len(uniqueQ))
	for i, qt := range uniqueQ {
		df := float64(c.df[qt])
		queryIDFs[i] = math.Log(1.0 + (nDocs-df+0.5)/(df+0.5))
	}
	type scored struct {
		item  indexedCatalogEntry
		score float64
	}
	results := make([]scored, 0, len(c.entries))
	for _, item := range c.entries {
		if !matchesNS(item) {
			continue
		}
		score := 0.0
		for i, qt := range uniqueQ {
			tf := item.termFreq[qt]
			if tf <= 0 {
				continue
			}
			denom := tf + bm25K1*(1.0-bm25B+bm25B*(item.docLen/c.avgLen))
			score += queryIDFs[i] * ((tf * (bm25K1 + 1.0)) / denom)
		}
		if score > 0 {
			results = append(results, scored{item: item, score: score})
		}
	}

	slices.SortFunc(results, func(a, b scored) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.item.entry.NormalizedName, b.item.entry.NormalizedName)
	})

	if len(results) > limit {
		results = results[:limit]
	}
	out := make([]CatalogListItem, len(results))
	for i, r := range results {
		out[i] = CatalogListItem{
			Name:     r.item.entry.NormalizedName,
			Summary:  r.item.compactSummary,
			ReadOnly: r.item.entry.ReadOnly,
			Score:    math.Round(r.score*10000) / 10000,
		}
	}
	return out
}

// Describe renders a deterministic TypeScript declaration for name from its
// live JSON Schema, strictly bounded to MaxDescribeBytes (16 KiB).
func (c *Catalog) Describe(name string) (string, error) {
	entry, ok := c.Resolve(name)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrToolNotFound, name)
	}
	var b strings.Builder
	if summary := strings.TrimSpace(entry.Summary); summary != "" {
		clean := runetrim.OneLine(strings.ReplaceAll(summary, "*/", "* /"))
		b.WriteString("/** ")
		b.WriteString(clean)
		b.WriteString(" */\n")
	}
	argsType := renderSchemaType(entry.Parameters, 0)
	if argsType == "" {
		argsType = "Record<string, any>"
	}
	fmt.Fprintf(&b, "declare function %s(args: %s): Promise<any>;", entry.NormalizedName, argsType)
	out := b.String()
	return capDescribeUTF8(out, MaxDescribeBytes), nil
}

func capDescribeUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "\n// ... truncated"
	budget := maxBytes - len(suffix)
	if budget <= 0 {
		return runetrim.Cut(s, maxBytes)
	}
	return runetrim.Cut(s, budget) + suffix
}

func renderSchemaType(schema map[string]any, depth int) string {
	return renderSchemaTypeWithParentProps(schema, nil, depth)
}

func renderSchemaTypeWithParentProps(schema, parentProps map[string]any, depth int) string {
	if len(schema) == 0 || depth > maxSchemaDepth {
		return "any"
	}

	if constVal, hasConst := schema["const"]; hasConst {
		return renderTSLiteral(constVal)
	}
	if enumVals, ok := asAnySlice(schema["enum"]); ok && len(enumVals) > 0 {
		parts := make([]string, 0, len(enumVals))
		for _, v := range enumVals {
			parts = append(parts, renderTSLiteral(v))
		}
		return strings.Join(parts, " | ")
	}

	ownProps, _ := schema["properties"].(map[string]any)
	mergedProps := mergeParentProps(parentProps, ownProps)

	// Render composition keywords (oneOf, anyOf, allOf) alongside any sibling
	// object properties/required fields rather than letting composition branches
	// discard the parent's declared argument shape.
	var compClauses []string
	for _, key := range []string{"oneOf", "anyOf"} {
		if variants, ok := asAnySlice(schema[key]); ok && len(variants) > 0 {
			parts := make([]string, 0, len(variants))
			for _, v := range variants {
				if m, ok := v.(map[string]any); ok {
					rendered := renderSchemaTypeWithParentProps(m, mergedProps, depth+1)
					if rendered != "" {
						parts = append(parts, rendered)
					}
				}
			}
			if len(parts) > 0 {
				clause := strings.Join(parts, " | ")
				if len(parts) > 1 {
					clause = "(" + clause + ")"
				}
				compClauses = append(compClauses, clause)
			}
		}
	}
	if allOf, ok := asAnySlice(schema["allOf"]); ok && len(allOf) > 0 {
		parts := make([]string, 0, len(allOf))
		for _, v := range allOf {
			if m, ok := v.(map[string]any); ok {
				rendered := renderSchemaTypeWithParentProps(m, mergedProps, depth+1)
				if rendered != "" {
					parts = append(parts, rendered)
				}
			}
		}
		if len(parts) > 0 {
			compClauses = append(compClauses, strings.Join(parts, " & "))
		}
	}

	base := ""
	switch {
	case len(ownProps) > 0:
		base = renderObjectTypeWithProps(schema, ownProps, parentProps, depth)
	case len(parentProps) > 0 && hasRequiredList(schema):
		// A refinement branch (e.g. {type:"object", required:["message"]}) that
		// narrows required fields without redeclaring properties inherits types
		// from the enclosing object's properties map.
		base = renderRequiredRefinement(schema, parentProps, depth)
	case len(compClauses) == 0:
		if rawType, ok := schema["type"]; ok {
			if t, ok := rawType.(string); ok {
				if t == "object" && len(parentProps) > 0 && hasNotConstraint(schema) {
					return "{}"
				}
				return renderSingleSchemaType(t, schema, depth)
			}
			if items, ok := asAnySlice(rawType); ok {
				parts := make([]string, 0, len(items))
				for _, item := range items {
					if ts, ok := item.(string); ok {
						parts = append(parts, renderSingleSchemaType(ts, schema, depth))
					}
				}
				if len(parts) > 0 {
					return strings.Join(parts, " | ")
				}
			}
		}
		if _, hasItems := schema["items"]; hasItems {
			return renderArrayType(schema, depth)
		}
		return "any"
	}

	if len(compClauses) == 0 {
		return base
	}
	if base == "" {
		// Unwrap redundant outer parentheses when a single union is the entire type.
		if len(compClauses) == 1 {
			c := compClauses[0]
			if strings.HasPrefix(c, "(") && strings.HasSuffix(c, ")") {
				return c[1 : len(c)-1]
			}
			return c
		}
		return strings.Join(compClauses, " & ")
	}
	return base + " & " + strings.Join(compClauses, " & ")
}

func mergeParentProps(parentProps, ownProps map[string]any) map[string]any {
	if len(parentProps) == 0 {
		return ownProps
	}
	if len(ownProps) == 0 {
		return parentProps
	}
	merged := maps.Clone(parentProps)
	for k, v := range ownProps {
		merged[k] = enrichPropFromParent(v, parentProps[k])
	}
	return merged
}

func enrichPropFromParent(own, parent any) any {
	ownMap, ok := own.(map[string]any)
	if !ok {
		return own
	}
	parentMap, ok := parent.(map[string]any)
	if !ok {
		return own
	}
	// If the branch narrows a property (e.g. array minItems:1 without repeating
	// items), carry over the parent's structural type definitions.
	if ownMap["type"] == "array" && ownMap["items"] == nil && parentMap["items"] != nil {
		cloned := maps.Clone(ownMap)
		cloned["items"] = parentMap["items"]
		return cloned
	}
	if ownMap["type"] == nil && ownMap["const"] == nil && ownMap["enum"] == nil && ownMap["properties"] == nil && ownMap["anyOf"] == nil && ownMap["oneOf"] == nil {
		return parentMap
	}
	return own
}

func requiredStringKeys(schema map[string]any) []string {
	reqs, ok := asAnySlice(schema["required"])
	if !ok || len(reqs) == 0 {
		return nil
	}
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		if rs, ok := r.(string); ok && rs != "" {
			out = append(out, rs)
		}
	}
	return out
}

func hasRequiredList(schema map[string]any) bool {
	return len(requiredStringKeys(schema)) > 0
}

func hasNotConstraint(schema map[string]any) bool {
	_, ok := schema["not"]
	return ok
}

func renderRequiredRefinement(schema, parentProps map[string]any, depth int) string {
	reqs := requiredStringKeys(schema)
	if len(reqs) == 0 {
		return "{}"
	}
	slices.Sort(reqs)
	parts := make([]string, 0, len(reqs))
	for _, k := range reqs {
		propType := "any"
		if ps, ok := parentProps[k].(map[string]any); ok {
			propType = renderSchemaTypeWithParentProps(ps, nil, depth+1)
		}
		parts = append(parts, formatTSPropKey(k)+": "+propType)
	}
	return "{ " + strings.Join(parts, "; ") + " }"
}

func renderObjectTypeWithProps(schema, props, parentProps map[string]any, depth int) string {
	if len(props) == 0 {
		return renderObjectType(schema, depth)
	}
	if len(parentProps) == 0 {
		return renderObjectType(schema, depth)
	}
	enriched := make(map[string]any, len(props))
	for k, v := range props {
		enriched[k] = enrichPropFromParent(v, parentProps[k])
	}
	cloned := maps.Clone(schema)
	cloned["properties"] = enriched
	return renderObjectType(cloned, depth)
}

func renderSingleSchemaType(t string, schema map[string]any, depth int) string {
	switch t {
	case "string":
		return "string"
	case "number", "integer":
		return "number"
	case "boolean":
		return "boolean"
	case "null":
		return "null"
	case "array":
		return renderArrayType(schema, depth)
	case "object":
		return renderObjectType(schema, depth)
	default:
		return "any"
	}
}

func renderArrayType(schema map[string]any, depth int) string {
	if items, ok := schema["items"].(map[string]any); ok {
		return "Array<" + renderSchemaType(items, depth+1) + ">"
	}
	return "Array<any>"
}

func renderObjectType(schema map[string]any, depth int) string {
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		if addl, ok := schema["additionalProperties"].(map[string]any); ok {
			return "Record<string, " + renderSchemaType(addl, depth+1) + ">"
		}
		return "Record<string, any>"
	}

	requiredSet := make(map[string]bool)
	if reqs, ok := asAnySlice(schema["required"]); ok {
		for _, r := range reqs {
			if rs, ok := r.(string); ok {
				requiredSet[rs] = true
			}
		}
	}

	keys := slices.Sorted(maps.Keys(props))

	indent := strings.Repeat("  ", depth+1)
	closeIndent := strings.Repeat("  ", depth)
	var b strings.Builder
	b.WriteString("{\n")
	for _, k := range keys {
		propSchema, _ := props[k].(map[string]any)
		if desc, _ := propSchema["description"].(string); strings.TrimSpace(desc) != "" {
			clean := runetrim.OneLine(strings.ReplaceAll(strings.TrimSpace(desc), "*/", "* /"))
			if len(clean) > 120 {
				clean = runetrim.Cut(clean, 120) + "..."
			}
			fmt.Fprintf(&b, "%s/** %s */\n", indent, clean)
		}
		opt := "?"
		if requiredSet[k] {
			opt = ""
		}
		fmt.Fprintf(&b, "%s%s%s: %s;\n", indent, formatTSPropKey(k), opt, renderSchemaType(propSchema, depth+1))
	}
	if addl, ok := schema["additionalProperties"].(map[string]any); ok {
		fmt.Fprintf(&b, "%s[key: string]: %s;\n", indent, renderSchemaType(addl, depth+1))
	}
	b.WriteString(closeIndent)
	b.WriteByte('}')
	return b.String()
}

func formatTSPropKey(k string) string {
	if isSimpleJSIdentifier(k) {
		return k
	}
	encoded, _ := json.Marshal(k)
	return string(encoded)
}

func isSimpleJSIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 && r >= '0' && r <= '9' {
			return false
		}
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '$' {
			return false
		}
	}
	return true
}

func renderTSLiteral(v any) string {
	encoded, err := json.Marshal(v)
	if err != nil {
		return "any"
	}
	return string(encoded)
}

func asAnySlice(v any) ([]any, bool) {
	if v == nil {
		return nil, false
	}
	if s, ok := v.([]any); ok {
		return s, true
	}
	if s, ok := v.([]string); ok {
		out := make([]any, len(s))
		for i := range s {
			out[i] = s[i]
		}
		return out, true
	}
	return nil, false
}

func inferNamespace(normName string) string {
	if rest, ok := strings.CutPrefix(normName, "mcp__"); ok {
		if ns, _, ok := strings.Cut(rest, "__"); ok {
			return ns
		}
	}
	return ""
}

var coreToolSynonyms = map[string][]string{
	"shell":      {"exec", "bash", "sh", "cmd", "command", "run", "terminal"},
	"read_file":  {"cat", "open", "view"},
	"write_file": {"save", "create"},
	"edit_file":  {"patch", "replace"},
	"grep":       {"search", "rg", "find"},
	"glob":       {"ls", "files"},
}

// compactCatalogSummary condenses a tool description for tools.list() and
// tools.search() to its first sentence and at most maxCatalogListSummaryRunes
// UTF-8 runes.
func compactCatalogSummary(summary string) string {
	s := strings.Join(strings.Fields(summary), " ")
	if s == "" {
		return ""
	}
	if end := firstSentenceEnd(s); end > 0 {
		s = s[:end]
	}
	runes := []rune(s)
	if len(runes) <= maxCatalogListSummaryRunes {
		return s
	}
	const ellipsis = "..."
	keep := max(maxCatalogListSummaryRunes-len(ellipsis), 0)
	return strings.TrimRight(string(runes[:keep]), " ,;:-") + ellipsis
}

func firstSentenceEnd(s string) int {
	for i := range len(s) {
		c := s[i]
		if c != '.' && c != '!' && c != '?' {
			continue
		}
		// Skip ellipses ("...") inside a sentence.
		if c == '.' && ((i > 0 && s[i-1] == '.') || (i+1 < len(s) && s[i+1] == '.')) {
			continue
		}
		if i+1 == len(s) {
			return i + 1
		}
		if s[i+1] == ' ' {
			return i + 1
		}
	}
	return 0
}

func buildWeightedTermFreq(e CatalogEntry) map[string]float64 {
	tf := make(map[string]float64)
	addWeighted := func(text string, weight float64) {
		for _, tok := range tokenize(text) {
			tf[tok] += weight
		}
	}
	addWeighted(e.NormalizedName, 3.0)
	if e.CanonicalName != e.NormalizedName {
		addWeighted(e.CanonicalName, 2.0)
	}
	if e.Namespace != "" {
		addWeighted(e.Namespace, 2.0)
	}
	if syns, ok := coreToolSynonyms[e.CanonicalName]; ok {
		for _, syn := range syns {
			addWeighted(syn, 2.0)
		}
	}
	addWeighted(e.Summary, 1.0)
	collectSchemaParamNames(e.Parameters, 0, func(paramName string) {
		addWeighted(paramName, 2.0)
	})
	return tf
}

func collectSchemaParamNames(schema map[string]any, depth int, visit func(string)) {
	if len(schema) == 0 || depth > 4 {
		return
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		for name, raw := range props {
			visit(name)
			if sub, ok := raw.(map[string]any); ok {
				collectSchemaParamNames(sub, depth+1, visit)
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		collectSchemaParamNames(items, depth+1, visit)
	}
}

// tokenize splits identifiers and prose into lowercase alphanumeric tokens,
// handling snake_case, kebab-case, dot-separated, and camelCase boundaries.
func tokenize(s string) []string {
	var tokens []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	var prev rune
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			prev = 0
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
			flush()
		}
		cur = append(cur, r)
		prev = r
	}
	flush()
	return tokens
}
