package openaichat

// AnyOfAsOneOf returns schema with every anyOf outside a not subschema rewritten
// as oneOf, and whether anything changed. A schema with no rewriteable anyOf is
// returned as the caller's own map.
//
// The GitHub Copilot Gemini Chat Completions endpoint rejects a request whose
// tool schema carries anyOf at the root or under a property, and accepts oneOf
// in both positions. Converting the keyword keeps each listed alternative and
// the "exactly one" reading matches the alternatives the manager schemas list.
//
// Two positions are deliberately left as advertised. The endpoint accepts anyOf
// under not, and rewriting it would turn "none of these" into "not exactly one
// of these", admitting argument combinations the negation excludes. A node that
// already carries oneOf keeps it: the converted list becomes the node's oneOf
// and the original oneOf moves into an allOf, so both "exactly one" constraints
// still apply instead of one replacing the other.
//
// The rewrite copies first. The caller's schema is the one the catalog priced
// and the tool registry validated, and no request may change it.
func AnyOfAsOneOf(schema map[string]any) (map[string]any, bool) {
	if schema == nil {
		return nil, false
	}
	cp, _ := copySchema(schema).(map[string]any)
	if cp == nil {
		return schema, false
	}
	if !rewriteAnyOf(cp) {
		return schema, false
	}
	return cp, true
}

// rewriteAnyOf rewrites one copied schema node and reports whether it changed
// the tree. It reads the same subschema tables the type supply walks, so a
// combinator it misses here is one that walk would miss too.
func rewriteAnyOf(n map[string]any) bool {
	changed := false
	if branches, ok := n["anyOf"].([]any); ok {
		if existing, has := n["oneOf"]; has {
			all, _ := n["allOf"].([]any)
			n["allOf"] = append(all, map[string]any{"oneOf": existing})
		}
		delete(n, "anyOf")
		n["oneOf"] = branches
		changed = true
	}
	for _, keyword := range mapSubschemaKeywords {
		children, ok := n[keyword].(map[string]any)
		if !ok {
			continue
		}
		for _, child := range children {
			if sub, ok := child.(map[string]any); ok && rewriteAnyOf(sub) {
				changed = true
			}
		}
	}
	for _, keyword := range listSubschemaKeywords {
		children, ok := n[keyword].([]any)
		if !ok {
			continue
		}
		for _, child := range children {
			if sub, ok := child.(map[string]any); ok && rewriteAnyOf(sub) {
				changed = true
			}
		}
	}
	for _, keyword := range singleSubschemaKeywords {
		if keyword == "not" {
			// Accepted as advertised, and a rewrite would change the negation's
			// meaning. Do not descend at all: the endpoint accepts anyOf anywhere
			// under a not.
			continue
		}
		if sub, ok := n[keyword].(map[string]any); ok && rewriteAnyOf(sub) {
			changed = true
		}
	}
	return changed
}
