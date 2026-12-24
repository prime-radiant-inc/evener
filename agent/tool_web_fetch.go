package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"golang.org/x/net/html"

	"primeradiant.com/evener/agent/internal/mdfence"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/internal/shorthash"
	"primeradiant.com/evener/llm"
)

const (
	webFetchTimeout               = 30 * time.Second
	webFetchMaxBytes              = 5 * 1024 * 1024 // 5 MiB
	webFetchMaxContent            = 100_000         // chars passed to cheap model
	webFetchRawFallbackMaxContent = 20_000          // chars returned when both models refuse
	webFetchUserAgent             = "evener/1.0"
	// Documentation hosts observed in #349 distinguish the fetcher UA from a
	// browser-shaped client; this is used for one deterministic 403/404 retry.
	webFetchAlternateUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// webFetchCacheKey returns a deterministic 16-char hex key for a URL.
func webFetchCacheKey(rawURL string) string {
	return shorthash.Sum([]byte(rawURL))
}

// htmlToMarkdown converts an HTML string to markdown, prepending a non-empty
// HTML document <title> as a top-level heading when no rendered body heading
// already carries it.
func htmlToMarkdown(rawHTML string) (string, error) {
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		return "", err
	}
	title := extractHTMLTitle(doc)
	mdBytes, err := htmltomarkdown.ConvertNode(doc)
	if err != nil {
		return "", err
	}
	md := string(mdBytes)
	if title == "" {
		return md, nil
	}
	heading, err := renderTitleHeading(title)
	if err != nil || heading == "" {
		return md, err
	}
	headingBody := strings.TrimPrefix(heading, "# ")
	trimmed := strings.TrimSpace(md)
	if strings.EqualFold(trimmed, title) || strings.EqualFold(trimmed, headingBody) || markdownHasTitleHeading(md, headingBody) {
		return md, nil
	}
	if trimmed == "" {
		return heading, nil
	}
	return heading + "\n\n" + md, nil
}

// extractHTMLTitle returns the collapsed text of the first HTML <title> inside
// <head> (per WHATWG HTML document.title), before ConvertNode mutates doc,
// ignoring foreign namespaces and inert containers such as <template>.
func extractHTMLTitle(doc *html.Node) string {
	head := findHTMLHead(doc)
	if head == nil {
		return ""
	}
	stack := pushHTMLChildren(nil, head)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if isInertHTMLElement(n) {
			continue
		}
		if n.Type == html.ElementNode && n.Data == "title" {
			return collapseHTMLWhitespace(htmlNodeText(n))
		}
		stack = pushHTMLChildren(stack, n)
	}
	return ""
}

func findHTMLHead(doc *html.Node) *html.Node {
	stack := []*html.Node{doc}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if isInertHTMLElement(n) {
			continue
		}
		if n.Type == html.ElementNode {
			if n.Data == "head" {
				return n
			}
			if n.Data == "body" {
				continue
			}
		}
		stack = pushHTMLChildren(stack, n)
	}
	return nil
}

func renderTitleHeading(title string) (string, error) {
	h1 := &html.Node{Type: html.ElementNode, Data: "h1"}
	h1.AppendChild(&html.Node{Type: html.TextNode, Data: title})
	out, err := htmltomarkdown.ConvertNode(h1)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func markdownHasTitleHeading(md, headingBody string) bool {
	var fences mdfence.Tracker
	for line := range strings.SplitSeq(md, "\n") {
		if fences.StepInBlock(line) {
			continue
		}
		body, ok := atxHeadingBody(line)
		if !ok {
			continue
		}
		trimmed := stripTrailingFragmentLink(body)
		if strings.EqualFold(body, headingBody) ||
			strings.EqualFold(trimmed, headingBody) ||
			strings.EqualFold(stripInlineFormatting(trimmed), headingBody) {
			return true
		}
	}
	return false
}

func atxHeadingBody(line string) (string, bool) {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 {
		return "", false
	}
	line = line[spaces:]
	hashes := 0
	for hashes < len(line) && line[hashes] == '#' {
		hashes++
	}
	if hashes == 0 || hashes > 6 || hashes >= len(line) || (line[hashes] != ' ' && line[hashes] != '\t') {
		return "", false
	}
	return strings.TrimSpace(line[hashes+1:]), true
}

func stripTrailingFragmentLink(s string) string {
	if !strings.HasSuffix(s, ")") {
		return s
	}
	mid := strings.LastIndex(s, "](#")
	if mid < 0 {
		return s
	}
	if strings.ContainsAny(s[mid+3:len(s)-1], ") \t") {
		return s
	}
	open := strings.LastIndex(s[:mid], "[")
	if open < 0 || (open > 0 && s[open-1] == '\\') {
		return s
	}
	return strings.TrimSpace(s[:open])
}

func stripInlineFormatting(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			b.WriteByte(s[i])
			b.WriteByte(s[i+1])
			i++
			continue
		}
		switch s[i] {
		case '*', '_', '`':
			continue
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func htmlNodeText(root *html.Node) string {
	var b strings.Builder
	stack := pushHTMLChildren(nil, root)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			continue
		}
		if isInertHTMLElement(n) {
			continue
		}
		stack = pushHTMLChildren(stack, n)
	}
	return b.String()
}

func isInertHTMLElement(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	if n.Namespace != "" {
		return true
	}
	switch n.Data {
	case "script", "style", "noscript", "iframe", "template", "textarea":
		return true
	default:
		return false
	}
}

func pushHTMLChildren(stack []*html.Node, n *html.Node) []*html.Node {
	for child := n.LastChild; child != nil; child = child.PrevSibling {
		stack = append(stack, child)
	}
	return stack
}

func collapseHTMLWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// webFetchCachePath returns the absolute per-fetch directory path under the XDG cache dir.
func webFetchCachePath(rawURL string) string {
	date := time.Now().UTC().Format("2006-01-02")
	key := webFetchCacheKey(rawURL)
	return filepath.Join(CacheDir(), "web_cache", date, key)
}

// httpDoer is the injectable seam for web_fetch's HTTP GET. *http.Client
// satisfies it; tests supply a fake transport so the fetch never hits the
// network. Nil on the session means the production default (http.DefaultClient).
type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// webFetchClient returns the session's injected HTTP client, or the process
// default when none was set (the production path).
func (s *Session) webFetchClient() httpDoer {
	if s.httpClient != nil {
		return s.httpClient
	}
	return http.DefaultClient
}

// webFetch performs the full web_fetch operation: HTTP GET, cache files, cheap model Q&A.
func (s *Session) webFetch(ctx context.Context, rawURL string, question string) (any, error) {
	return s.webFetchWithRuntime(ctx, rawURL, question, webFetchRuntime{
		cachePath:  webFetchCachePath,
		mkdirAll:   os.MkdirAll,
		writeFile:  os.WriteFile,
		toMarkdown: htmlToMarkdown,
		newRequest: http.NewRequestWithContext,
	})
}

type webFetchRuntime struct {
	cachePath  func(string) string
	mkdirAll   func(string, os.FileMode) error
	writeFile  func(string, []byte, os.FileMode) error
	toMarkdown func(string) (string, error)
	newRequest func(context.Context, string, string, io.Reader) (*http.Request, error)
}

func (s *Session) webFetchWithRuntime(ctx context.Context, rawURL string, question string, rt webFetchRuntime) (any, error) {
	// Validate URL scheme.
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q: only http and https are supported", u.Scheme)
	}

	// HTTP GET with timeout.
	httpCtx, cancel := context.WithTimeout(ctx, webFetchTimeout)
	defer cancel()

	newRequest := func(userAgent string) (*http.Request, error) {
		req, err := rt.newRequest(httpCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		return req, nil
	}

	req, err := newRequest(webFetchUserAgent)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	resp, err := s.webFetchClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching URL: %w", err)
	}

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		if err := httpCtx.Err(); err != nil {
			return nil, fmt.Errorf("fetching URL: %w", err)
		}
		retryReq, err := newRequest(webFetchAlternateUserAgent)
		if err != nil {
			return nil, fmt.Errorf("creating retry request: %w", err)
		}
		resp, err = s.webFetchClient().Do(retryReq)
		if err != nil {
			return nil, fmt.Errorf("fetching URL after alternate user agent: %w", err)
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d %s", resp.StatusCode, resp.Status)
	}

	// Read body with size limit, keeping one extra byte to detect overflow.
	body, err := io.ReadAll(io.LimitReader(resp.Body, webFetchMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}
	bodyTruncated := len(body) > webFetchMaxBytes
	if bodyTruncated {
		body = body[:webFetchMaxBytes]
	}

	contentType := resp.Header.Get("Content-Type")
	rawExt := extFromContentType(contentType)
	if rawExt != ".pdf" && bytes.HasPrefix(body, []byte("%PDF-")) {
		rawExt = ".pdf"
	}
	isHTML := rawExt == ".html"
	sizeBytes := len(body)

	// Per-fetch cache directory (absolute XDG path).
	fetchDir := rt.cachePath(rawURL)
	if err := rt.mkdirAll(fetchDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating cache dir: %w", err)
	}

	// Write raw file.
	rawName := "raw" + rawExt
	rawPath := filepath.Join(fetchDir, rawName)
	if err := rt.writeFile(rawPath, body, 0o644); err != nil {
		return nil, fmt.Errorf("writing raw file: %w", err)
	}

	// PDFs are binary: retain the raw file and return a pointer instead of
	// feeding raw bytes to the text summarizer.
	if rawExt == ".pdf" {
		return map[string]any{
			"fallback":          "raw",
			"fallback_reason":   "binary_content",
			"raw_file":          rawPath,
			"url":               rawURL,
			"content_type":      contentType,
			"size_bytes":        sizeBytes,
			"truncated":         bodyTruncated,
			"content_untrusted": true,
		}, nil
	}

	// Convert to markdown if HTML; otherwise use raw content for the cheap model.
	var readableContent string
	mdPath := ""
	if isHTML {
		md, err := rt.toMarkdown(string(body))
		if err != nil {
			// Fall back to raw content if conversion fails.
			readableContent = string(body)
		} else {
			readableContent = md
			mdPath = filepath.Join(fetchDir, "rendered.md")
			if err := rt.writeFile(mdPath, []byte(md), 0o644); err != nil {
				return nil, fmt.Errorf("writing rendered markdown: %w", err)
			}
		}
	} else {
		readableContent = string(body)
	}

	// Truncate content for the fast model, retaining the complete converted
	// content for the bounded raw fallback below.
	contentChars := utf8.RuneCountInString(readableContent)
	modelContent := runetrim.Cut(readableContent, webFetchMaxContent)
	truncated := bodyTruncated || modelContent != readableContent

	// ToolsOnly sessions carry no Evener auxiliary LLM provider; return the
	// bounded converted content directly to the external harness's own model.
	if s.cfg.ToolsOnly {
		return webFetchRawFallbackResult(webFetchFallback{
			reason:        "tools_only_raw_content",
			content:       readableContent,
			contentType:   contentType,
			sizeBytes:     sizeBytes,
			rawPath:       rawPath,
			mdPath:        mdPath,
			rawURL:        rawURL,
			question:      question,
			bodyTruncated: bodyTruncated,
		}), nil
	}

	// Call the fast model to answer the question.
	p := s.currentProfile()
	auxReq := llm.Request{
		Messages: []llm.Message{
			llm.System("You are a web content analyst. Read the provided content and answer the user's question concisely."),
			llm.User(fmt.Sprintf("URL: %s\n\nQuestion: %s\n\nContent:\n%s", rawURL, question, modelContent)),
		},
	}

	completion, err := s.auxLLM.Complete(ctx, p, singlecall.CompleteRequest{Request: auxReq})
	cheapResp := completion.Response
	if err != nil {
		if errors.Is(err, singlecall.ErrAllModelsRefused) || errors.Is(err, llm.ErrToolsForbidden) {
			fallbackReason := "both_models_refused"
			if errors.Is(err, llm.ErrToolsForbidden) {
				fallbackReason = "tools_forbidden"
			}
			return webFetchRawFallbackResult(webFetchFallback{
				reason:        fallbackReason,
				content:       readableContent,
				contentType:   contentType,
				sizeBytes:     sizeBytes,
				rawPath:       rawPath,
				mdPath:        mdPath,
				rawURL:        rawURL,
				question:      question,
				bodyTruncated: bodyTruncated,
			}), nil
		}
		return nil, fmt.Errorf("cheap model call failed: %w", err)
	}

	result := map[string]any{
		"answer":        cheapResp.Text(),
		"raw_file":      rawPath,
		"url":           rawURL,
		"content_type":  contentType,
		"size_bytes":    sizeBytes,
		"content_chars": contentChars,
		"truncated":     truncated,
	}
	if mdPath != "" {
		result["markdown_file"] = mdPath
	}

	return result, nil
}

// webFetchFallback describes the bounded raw-content result returned when the
// fast summarizer cannot produce an answer.
type webFetchFallback struct {
	reason        string
	content       string
	contentType   string
	sizeBytes     int
	rawPath       string
	mdPath        string
	rawURL        string
	question      string
	bodyTruncated bool
}

// webFetchRawFallbackResult emits the converted page itself, bounded for the
// model context, whenever summarization is refused or skipped: both models
// refused or the request forbade tools. mdPath is included when the page was
// converted.
func webFetchRawFallbackResult(f webFetchFallback) map[string]any {
	fallbackContent, truncated := truncateWebFetchContent(f.content, webFetchRawFallbackMaxContent)
	truncated = truncated || f.bodyTruncated
	result := map[string]any{
		"fallback":          "raw",
		"fallback_reason":   f.reason,
		"content":           fallbackContent,
		"content_source":    "raw",
		"content_truncated": truncated,
		"content_limit":     webFetchRawFallbackMaxContent,
		"content_chars":     utf8.RuneCountInString(f.content),
		"truncated":         truncated,
		"content_untrusted": true,
		"raw_file":          f.rawPath,
		"url":               f.rawURL,
		"source_url":        f.rawURL,
		"question":          f.question,
		"content_type":      f.contentType,
		"size_bytes":        f.sizeBytes,
	}
	if f.mdPath != "" {
		result["content_source"] = "converted_markdown"
		result["markdown_file"] = f.mdPath
	}
	return result
}

// truncateWebFetchContent bounds fallback content by Unicode characters so the
// returned text is valid UTF-8 and the advertised limit is deterministic.
func truncateWebFetchContent(content string, limit int) (string, bool) {
	if limit <= 0 {
		return content, false
	}
	runes := []rune(content)
	if len(runes) <= limit {
		return content, false
	}
	return string(runes[:limit]), true
}

// extFromContentType returns a file extension for a content type.
func extFromContentType(ct string) string {
	ct = strings.ToLower(ct)
	switch {
	case strings.Contains(ct, "text/html"):
		return ".html"
	case strings.Contains(ct, "application/json"):
		return ".json"
	case strings.Contains(ct, "text/plain"):
		return ".txt"
	case strings.Contains(ct, "text/xml"), strings.Contains(ct, "application/xml"):
		return ".xml"
	case strings.Contains(ct, "application/pdf"):
		return ".pdf"
	default:
		return ".bin"
	}
}
