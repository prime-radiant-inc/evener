package skillstate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// ContentPresent reports whether the request carries one complete
// typed skill-context envelope whose canonical name, source, and rendered
// digest match identity exactly. It reads only well-formed envelope carriers;
// it never infers activation intent from arbitrary user text.
func ContentPresent(req llm.Request, identity schema.SkillContentIdentity) bool {
	if identity.Name == "" || identity.RenderedDigest == "" {
		return false
	}
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			var content string
			switch part.Kind {
			case llm.ContentText:
				content = part.Text
			case llm.ContentToolResult:
				if part.ToolResult == nil {
					continue
				}
				content, _ = part.ToolResult.Content.(string)
			default:
				continue
			}
			if envelopeCarriesIdentity(content, identity) {
				return true
			}
		}
	}
	return false
}

// ContentInTurns reports whether the retained history itself
// carries one complete typed skill-context envelope whose canonical name,
// source, and rendered digest match identity exactly — the reuse check for
// content that survived a fold in the retained tail or was restored by
// another activation. Like ContentPresent it reads only
// well-formed envelope carriers, never inferring intent from arbitrary text.
func ContentInTurns(turns []schema.Turn, identity schema.SkillContentIdentity) bool {
	if identity.Name == "" || identity.RenderedDigest == "" {
		return false
	}
	for _, turn := range turns {
		for _, part := range turn.Message.Content {
			var content string
			switch part.Kind {
			case llm.ContentText:
				content = part.Text
			case llm.ContentToolResult:
				if part.ToolResult == nil {
					continue
				}
				content, _ = part.ToolResult.Content.(string)
			default:
				continue
			}
			if envelopeCarriesIdentity(content, identity) {
				return true
			}
		}
	}
	return false
}

// envelopeCarriesIdentity scans content for complete skill-context envelopes
// and reports whether one matches identity's name, source, and rendered digest.
func envelopeCarriesIdentity(content string, identity schema.SkillContentIdentity) bool {
	const open, closeTag = "<skill-context>\n", "\n</skill-context>"
	rest := content
	for {
		i := strings.Index(rest, open)
		if i < 0 {
			return false
		}
		rest = rest[i+len(open):]
		j := strings.Index(rest, closeTag)
		if j < 0 {
			return false
		}
		raw := open + rest[:j] + closeTag
		var document struct {
			Name   string `json:"name"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal([]byte(rest[:j]), &document); err == nil &&
			document.Name == identity.Name && document.Source == identity.Source {
			digest := sha256.Sum256([]byte(raw))
			if hex.EncodeToString(digest[:]) == identity.RenderedDigest {
				return true
			}
		}
		rest = rest[j+len(closeTag):]
	}
}
