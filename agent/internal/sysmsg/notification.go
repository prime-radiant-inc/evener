package sysmsg

import "strings"

// escapeNotificationText makes text safe to interpolate into a
// <job-notification> wrapper, in two steps. First, invalid UTF-8 (job output
// and agent-composed text carry no encoding guarantee) is replaced with
// U+FFFD via strings.ToValidUTF8, so the returned block is always valid
// UTF-8. Before 522f25ab9, attribute values were rendered with fmt's %q verb,
// which escapes invalid UTF-8 as a side effect; that commit switched
// attributes to this function without also carrying over the ToValidUTF8 call
// the body-text call sites already had, so a raw invalid byte in a value like
// a job's Reason reached the rendered block unescaped (the
// FuzzShellNotificationRenderProgram regression corpus catches it). Second, &
// < > " are HTML-entity-escaped so the content cannot prematurely close an
// attribute value, close the opening tag early, terminate the block via a
// literal </job-notification>, or forge a second block. & is escaped first so
// the other entities are not themselves escaped a second time.
// decodeNotificationAttributeEntities in the shared TypeScript parser is the
// paired decoder.
func escapeNotificationText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, `"`, "&quot;")
	return s
}

// EscapeNotificationBody makes text safe to interpolate into the body of a
// notification wrapper. Escape & first to preserve literal entity text, then
// < to prevent forged tags. The shared TypeScript decodeNotificationEntities
// decodes exactly those two entities once. Quotes and > stay literal because
// body text is not inside a quoted attribute. Invalid UTF-8 becomes U+FFFD.
func EscapeNotificationBody(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return s
}

// NotificationAttr renders one key="value" wrapper attribute with value
// escaped by escapeNotificationText, so a delimiter inside value cannot move
// the opening tag's own boundary (the web parser's tag match is naive about
// quoting and stops at the first literal '>').
func NotificationAttr(key, value string) string {
	return key + `="` + escapeNotificationText(value) + `"`
}
