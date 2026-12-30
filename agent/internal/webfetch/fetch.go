// Package webfetch owns the web_fetch tool: the sandbox network gate, the HTTP
// fetch, its per-fetch cache files, the HTML-to-markdown conversion and the
// auxiliary-model summarization with its raw-content fallbacks.
package webfetch

import (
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

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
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

// webFetchCachePath returns the absolute per-fetch directory path under the
// owner's cache root.
func webFetchCachePath(cacheDir, rawURL string) string {
	date := time.Now().UTC().Format("2006-01-02")
	key := webFetchCacheKey(rawURL)
	return filepath.Join(cacheDir, "web_cache", date, key)
}

// Deps supplies the inputs a fetch reads from its owner when the fetch runs.
// Every member is a function so nothing is sampled at registration: a client
// swap, a model switch or a relocated cache takes effect on the next fetch.
type Deps struct {
	// CacheDir returns the absolute cache root the raw and rendered pages
	// are filed under.
	CacheDir func() string
	// Client issues the HTTP GET; a nil result selects http.DefaultClient,
	// the production path.
	Client func() *http.Client
	// ToolsOnly reports that the owner carries no auxiliary model, so the
	// converted page returns directly instead of a summarizer's answer.
	ToolsOnly func() bool
	// Profile returns the profile the auxiliary call routes through.
	Profile func() *provider.Profile
	// Complete asks the owner's auxiliary model to answer over the converted page.
	Complete func(ctx context.Context, profile *provider.Profile, req singlecall.CompleteRequest) (singlecall.Completion, error)
}

// client returns the owner's HTTP client for one fetch, or the process
// default when none was supplied.
func (d Deps) client() *http.Client {
	if c := d.Client(); c != nil {
		return c
	}
	return http.DefaultClient
}

// fetch performs the full web_fetch operation: HTTP GET, cache files, cheap model Q&A.
func fetch(ctx context.Context, deps Deps, rawURL string, question string) (any, error) {
	return fetchWithRuntime(ctx, deps, rawURL, question, webFetchRuntime{
		cachePath:  func(rawURL string) string { return webFetchCachePath(deps.CacheDir(), rawURL) },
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

func fetchWithRuntime(ctx context.Context, deps Deps, rawURL string, question string, rt webFetchRuntime) (any, error) {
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

	client := deps.client()
	resp, err := client.Do(req)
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
		resp, err = client.Do(retryReq)
		if err != nil {
			return nil, fmt.Errorf("fetching URL after alternate user agent: %w", err)
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d %s", resp.StatusCode, resp.Status)
	}

	// Read body with size limit.
	body, err := io.ReadAll(io.LimitReader(resp.Body, webFetchMaxBytes))
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	contentType := resp.Header.Get("Content-Type")
	rawExt := extFromContentType(contentType)
	isHTML := rawExt == ".html"
	sizeBytes := len(body)

	// Per-fetch cache directory (absolute path under the owner's cache root).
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
	modelContent := runetrim.Cut(readableContent, webFetchMaxContent)

	// ToolsOnly owners carry no Evener auxiliary LLM provider; return the
	// bounded converted content directly to the external harness's own model.
	if deps.ToolsOnly() {
		return webFetchRawFallbackResult(webFetchFallback{
			reason:      "tools_only_raw_content",
			content:     readableContent,
			contentType: contentType,
			sizeBytes:   sizeBytes,
			rawPath:     rawPath,
			mdPath:      mdPath,
			rawURL:      rawURL,
			question:    question,
		}), nil
	}

	// Call the fast model to answer the question.
	p := deps.Profile()
	auxReq := llm.Request{
		Messages: []llm.Message{
			llm.System("You are a web content analyst. Read the provided content and answer the user's question concisely."),
			llm.User(fmt.Sprintf("URL: %s\n\nQuestion: %s\n\nContent:\n%s", rawURL, question, modelContent)),
		},
	}

	completion, err := deps.Complete(ctx, p, singlecall.CompleteRequest{Request: auxReq})
	cheapResp := completion.Response
	if err != nil {
		if errors.Is(err, singlecall.ErrAllModelsRefused) || errors.Is(err, llm.ErrToolsForbidden) {
			fallbackReason := "both_models_refused"
			if errors.Is(err, llm.ErrToolsForbidden) {
				fallbackReason = "tools_forbidden"
			}
			return webFetchRawFallbackResult(webFetchFallback{
				reason:      fallbackReason,
				content:     readableContent,
				contentType: contentType,
				sizeBytes:   sizeBytes,
				rawPath:     rawPath,
				mdPath:      mdPath,
				rawURL:      rawURL,
				question:    question,
			}), nil
		}
		return nil, fmt.Errorf("cheap model call failed: %w", err)
	}

	result := map[string]any{
		"answer":       cheapResp.Text(),
		"raw_file":     rawPath,
		"url":          rawURL,
		"content_type": contentType,
		"size_bytes":   sizeBytes,
	}
	if mdPath != "" {
		result["markdown_file"] = mdPath
	}

	return result, nil
}

// webFetchFallback describes the bounded raw-content result returned when the
// fast summarizer cannot produce an answer.
type webFetchFallback struct {
	reason      string
	content     string
	contentType string
	sizeBytes   int
	rawPath     string
	mdPath      string
	rawURL      string
	question    string
}

// webFetchRawFallbackResult emits the converted page itself, bounded for the
// model context, whenever summarization is refused or skipped: both models
// refused or the request forbade tools. mdPath is included when the page was
// converted.
func webFetchRawFallbackResult(f webFetchFallback) map[string]any {
	fallbackContent, truncated := truncateWebFetchContent(f.content, webFetchRawFallbackMaxContent)
	result := map[string]any{
		"fallback":          "raw",
		"fallback_reason":   f.reason,
		"content":           fallbackContent,
		"content_source":    "raw",
		"content_truncated": truncated,
		"content_limit":     webFetchRawFallbackMaxContent,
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
	default:
		return ".bin"
	}
}
