package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/argrepair"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/fspaths"
	"primeradiant.com/evener/internal/apptranscript"
)

var outputImageMarshal = json.Marshal
var outputImageResolve = resolveOutputImageFile
var outputImageStat = os.Stat
var outputImageReadFile = os.ReadFile
var outputImageEvalSymlinks = filepath.EvalSymlinks
var outputImageRel = filepath.Rel
var outputImageDecodeArguments = decodeOutputImageArguments

// decodeOutputImageArguments repairs and decodes one call's JSON argument
// bytes into the keyed form a file tool reads its path from. The live path
// emits byte-faithful ArgumentsJSON, so a repairable-malformed
// read_file/write_file call carries invalid JSON: repair it here the way the
// live path already repaired the same bytes to dispatch the call, so the
// file-backed thumbnail recovers the path instead of producing nothing.
func decodeOutputImageArguments(argumentsJSON string) map[string]any {
	var args map[string]any
	_ = json.Unmarshal(argrepair.RepairJSON([]byte(argumentsJSON)), &args)
	return args
}

const outputImageMaxCandidates = 20
const outputImageMaxRendered = 8
const outputImageMaxBytes = 8 * 1024 * 1024

func outputImagesForToolCall(sessionID, cwd, toolName, argumentsJSON, output string) []appwire.OutputImage {
	return resolveOutputImageCandidates(sessionID, cwd, outputImageCandidatesForToolCall(toolName, argumentsJSON, output))
}

// outputImageCandidatesForToolCall lists the image candidates one call names:
// the file a file tool's own arguments point at, then the files a
// result-producing tool's output names.
func outputImageCandidatesForToolCall(toolName, argumentsJSON, output string) []outputImageCandidate {
	candidates := outputImageArgumentCandidates(toolName, argumentsJSON)
	// File tools keep the argument-derived preview; only tools that name files
	// they produced scan their output.
	if apptranscript.ProducesOutputImages(toolName) {
		source := outputImageSourceForTool(toolName)
		for _, p := range apptranscript.ScanOutputImagePaths(output, outputImageMaxCandidates) {
			candidates = append(candidates, outputImageCandidate{path: p, source: source})
		}
	}
	return candidates
}

// outputImageArgumentCandidates lists the paths a file tool's arguments name.
// Only the three file tools read them, so every other call's argument bytes
// are never decoded.
func outputImageArgumentCandidates(toolName, argumentsJSON string) []outputImageCandidate {
	source := ""
	switch toolName {
	case "write_file", "edit_file":
		source = "written-file"
	case "read_file":
		// read_file's own file_path/path arg names the file it read, same
		// shape as write_file/edit_file's own arg - a distinct source tag
		// ("read-file", not "written-file") since this file wasn't written by
		// the call. This is the file-backed, re-read-from-disk path:
		// /doc/image, already live-session-capable (unlike the sha-addressed
		// /s/.../images/ route a past thread read separately attaches via
		// projectReplayOutputImages for the same call, source "tool-result" -
		// appendOutputImagesUnique's sha-first key, below, is what keeps those
		// two from showing the same image twice when both are present on a
		// past read (kata 1nr4).
		source = "read-file"
	default:
		return nil
	}
	args := outputImageDecodeArguments(argumentsJSON)
	var candidates []outputImageCandidate
	for _, key := range []string{"file_path", "path"} {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			candidates = append(candidates, outputImageCandidate{path: v, source: source})
		}
	}
	return candidates
}

type outputImageCandidate struct {
	path   string
	source string
}

// outputImageHasSupportedExtension is the pre-filter that keeps ordinary
// source files from being opened and content-sniffed as images.
func outputImageHasSupportedExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

// resolveOutputImageCandidates resolves the file-backed route for each
// candidate that names an image by extension, deduplicating by route. A
// candidate named twice resolves once: both the output a call's images were
// scanned from and its outline metadata can name the same path.
func resolveOutputImageCandidates(sessionID, cwd string, candidates []outputImageCandidate) []appwire.OutputImage {
	out := make([]appwire.OutputImage, 0, min(len(candidates), outputImageMaxRendered))
	seenCandidates := make(map[outputImageCandidate]struct{}, len(candidates))
	seen := map[string]struct{}{}
	for _, c := range candidates {
		if !outputImageHasSupportedExtension(c.path) {
			continue
		}
		if _, exists := seenCandidates[c]; exists {
			continue
		}
		seenCandidates[c] = struct{}{}
		img, ok := outputImageResolve(sessionID, cwd, c.path, c.source)
		if !ok || img.URL == "" {
			continue
		}
		if _, exists := seen[img.URL]; exists {
			continue
		}
		seen[img.URL] = struct{}{}
		out = append(out, img)
		if len(out) >= outputImageMaxRendered {
			break
		}
	}
	return out
}

// outputImagesForOutlineItem resolves the same file-backed routes for an
// outline item whose arguments are stripped. The display target and the
// pre-extracted image paths are the only path evidence such an item carries.
//
// The call's own candidates resolve first and the metadata-derived ones
// follow them, as they do on a full item; a metadata path the call's own
// arguments or output already named is not read and hashed a second time.
func outputImagesForOutlineItem(sessionID, cwd, toolName, argumentsJSON, output string, meta *appwire.ThreadItemOutlineMeta) []appwire.OutputImage {
	named := outputImageCandidatesForToolCall(toolName, argumentsJSON, output)
	images := resolveOutputImageCandidates(sessionID, cwd, named)
	if meta == nil {
		return images
	}
	source := outputImageSourceForTool(toolName)
	extra := outputImageOutlineCandidates(toolName, source, meta)
	seen := make(map[outputImageCandidate]struct{}, len(named))
	for _, c := range named {
		seen[c] = struct{}{}
	}
	unnamed := extra[:0]
	for _, c := range extra {
		if _, ok := seen[c]; !ok {
			unnamed = append(unnamed, c)
		}
	}
	if len(unnamed) == 0 {
		return images
	}
	return appendOutputImagesUnique(images, resolveOutputImageCandidates(sessionID, cwd, unnamed))
}

// outputImageOutlineCandidates lists the image candidates an outline item's
// metadata names, tagged with the source its call's images carry.
func outputImageOutlineCandidates(toolName, source string, meta *appwire.ThreadItemOutlineMeta) []outputImageCandidate {
	var candidates []outputImageCandidate
	if outputImageHasSupportedExtension(meta.SummaryTarget) {
		candidates = append(candidates, outputImageCandidate{path: meta.SummaryTarget, source: source})
	}
	// A daemon from before output scanning is scoped to result-producing
	// tools stores a file's textual mention in outputImagePaths; only a tool
	// that produces files contributes output-derived paths.
	if apptranscript.ProducesOutputImages(toolName) {
		for _, path := range meta.OutputImagePaths {
			candidates = append(candidates, outputImageCandidate{path: path, source: source})
		}
	}
	return candidates
}

// clearNonProducingOutlineImagePaths drops output-derived image paths a
// previous-version daemon recorded for a tool that does not produce files, so
// the row keeps the producing-tools contract on the wire. It replaces the
// item's meta rather than editing the daemon's, which a cached response may
// still hold.
func clearNonProducingOutlineImagePaths(item *appwire.ThreadItem) bool {
	if item.OutlineMeta == nil || len(item.OutlineMeta.OutputImagePaths) == 0 || apptranscript.ProducesOutputImages(item.ToolName) {
		return false
	}
	meta := *item.OutlineMeta
	meta.OutputImagePaths = nil
	item.OutlineMeta = &meta
	return true
}

func outputImageSourceForTool(toolName string) string {
	switch toolName {
	case "read_file":
		return "read-file"
	case "write_file", "edit_file", "apply_patch":
		return "written-file"
	default:
		return "shell-path"
	}
}

// enrichOutputImageNotification completes a live tool call's output images on
// their way to the browser, in the call items a history/updated carries and
// the tool item an overlay/upserted carries, and routes the images a relayed
// user message carries by their sha: it adds the file-backed
// descriptors this hub can resolve by re-reading the call's own file argument
// off disk, and it stamps the sha-addressed route onto whatever descriptors
// the daemon minted without one (see stampOutputImageURLs).
//
// Only the sha stamp works without a cwd, so a session whose working directory
// is unknown still gets its tool-result thumbnails.
func enrichOutputImageNotification(sessionID, cwd string, argsByCallID map[string]string, notification appwire.Notification) appwire.Notification {
	sessionID = strings.TrimSpace(sessionID)
	cwd = strings.TrimSpace(cwd)
	if sessionID == "" {
		return notification
	}
	enrich := func(item *appwire.ThreadItem) bool {
		return enrichOutputImageItem(sessionID, cwd, argsByCallID, item)
	}
	switch notification.Method {
	case appwire.NotifyHistoryUpdated:
		return rewriteNotificationField(notification, "items", func(items *[]appwire.ThreadItem) bool {
			changed := false
			for i := range *items {
				item := &(*items)[i]
				changed = enrich(item) || changed
				// A user message's images carry their sha, as on a read.
				changed = stampInputImageURLs(sessionID, item.Images) || changed
			}
			return changed
		})
	case appwire.NotifyOverlayUpserted:
		return rewriteNotificationField(notification, "item", func(item *appwire.OverlayItem) bool {
			return enrich(&item.Item)
		})
	}
	return notification
}

// rewriteNotificationField decodes one field of notification's params,
// lets edit change it, and re-encodes the params only when edit reports a
// change, so a frame the hub has nothing to add passes through byte for byte.
func rewriteNotificationField[T any](notification appwire.Notification, field string, edit func(*T) bool) appwire.Notification {
	var params map[string]json.RawMessage
	if len(notification.Params) == 0 || json.Unmarshal(notification.Params, &params) != nil {
		return notification
	}
	var value T
	if raw := params[field]; len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return notification
	}
	if !edit(&value) {
		return notification
	}
	encoded, err := outputImageMarshal(value)
	if err != nil {
		return notification
	}
	params[field] = encoded
	data, err := outputImageMarshal(params)
	if err != nil {
		return notification
	}
	notification.Params = data
	return notification
}

// enrichOutputImageItem completes one tool call item's output images once the
// call has finished, remembering a running call's arguments for when it does.
// It reports whether it changed the item.
func enrichOutputImageItem(sessionID, cwd string, argsByCallID map[string]string, item *appwire.ThreadItem) bool {
	if item.Type != "commandExecution" {
		return false
	}
	if argsByCallID != nil && item.CallID != "" && item.ArgumentsJSON != "" {
		argsByCallID[item.CallID] = item.ArgumentsJSON
	}
	if item.Status == appwire.TurnStatusInProgress {
		return false
	}
	var fileBacked []appwire.OutputImage
	if cwd != "" {
		argsJSON := item.ArgumentsJSON
		if argsJSON == "" && item.CallID != "" {
			argsJSON = argsByCallID[item.CallID]
		}
		fileBacked = outputImagesForToolCall(sessionID, cwd, item.ToolName, argsJSON, item.Output)
	}
	if argsByCallID != nil && item.CallID != "" {
		delete(argsByCallID, item.CallID)
	}
	images := appendOutputImagesUnique(item.OutputImages, fileBacked)
	stamped := stampOutputImageURLs(sessionID, images)
	if len(fileBacked) == 0 && !stamped {
		return false
	}
	item.OutputImages = images
	return true
}

// stampOutputImageURLs fills in the route this hub serves sha-addressed image
// bytes on (handleSessionImage, image_serve.go) for every descriptor that
// names its content by sha but carries no route to fetch it from. It reports
// whether it changed anything.
//
// Producers deliberately leave that URL empty: the agent minting a live
// descriptor (events.ToolResultOutputImage) and the transcript projector
// minting the reload counterpart (apptranscript.ToolResultOutputImages) both
// know the sha and neither knows the serving route. This is the one place that
// decision is made, for live turns and reloaded ones alike.
//
// A descriptor that already carries a URL is left alone: the file-backed
// mechanism above resolves its own /doc/image route for the same bytes, and
// that route serves a file this hub can re-read rather than a sha it has to
// scan the transcript for.
func stampOutputImageURLs(sessionID string, images []appwire.OutputImage) bool {
	if sessionID == "" {
		return false
	}
	stamped := false
	for i := range images {
		if images[i].URL == "" && images[i].SHA != "" {
			images[i].URL = sessionImageURL(sessionID, images[i].SHA)
			stamped = true
		}
	}
	return stamped
}

// stampSessionImageURLs is stampOutputImageURLs over every item of every turn,
// plus the replayed user-input images: apptranscript.AddressedImageProjector strips their
// bytes and records the sha in metadata, and handleSessionImage serves exactly
// that sha back, so the fetchable route belongs on the item itself (kata ck8z)
// rather than being left for the client to reconstruct from metadata.
func stampSessionImageURLs(sessionID string, turns []appwire.Turn) {
	if sessionID == "" {
		return
	}
	for ti := range turns {
		for ii := range turns[ti].Items {
			stampOutputImageURLs(sessionID, turns[ti].Items[ii].OutputImages)
			stampInputImageURLs(sessionID, turns[ti].Items[ii].Images)
		}
	}
}

// stampInputImageURLs gives each sha-bearing input image its sha route,
// leaving already-routed images and sha-less inline images alone. It reports
// whether it changed anything.
func stampInputImageURLs(sessionID string, images []appwire.InputItem) bool {
	stamped := false
	for i := range images {
		if images[i].URL != "" {
			continue
		}
		sha := strings.TrimSpace(images[i].Metadata["sha"])
		if sha == "" {
			continue
		}
		images[i].URL = sessionImageURL(sessionID, sha)
		stamped = true
	}
	return stamped
}

// stampThreadImageURLs is stampSessionImageURLs over a whole thread, resolving
// the session the same way the file-backed enrichment does.
func stampThreadImageURLs(thread appwire.Thread) appwire.Thread {
	sessionID := strings.TrimSpace(thread.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(thread.ID)
	}
	stampSessionImageURLs(sessionID, thread.Turns)
	return thread
}

func sessionImageURL(sessionID, sha string) string {
	return "/s/" + url.PathEscape(sessionID) + "/images/" + sha
}

func supportedOutputImageMedia(data []byte, _ string) (string, bool) {
	if len(data) == 0 {
		return "", false
	}
	ct := http.DetectContentType(data)
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return ct, true
	}
	// http.DetectContentType can return octet-stream for small WebP samples; allow
	// only when the RIFF/WEBP signature is present.
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "image/webp", true
	}
	return "", false
}

func resolveOutputImageFile(sessionID, cwd, candidate, source string) (appwire.OutputImage, bool) {
	abs, err := fspaths.ResolveInRoot(cwd, candidate)
	if err != nil {
		return appwire.OutputImage{}, false
	}
	data, info, ok := readOutputImageFile(abs)
	if !ok {
		return appwire.OutputImage{}, false
	}
	mediaType, ok := supportedOutputImageMedia(data, filepath.Base(abs))
	if !ok {
		return appwire.OutputImage{}, false
	}
	realRoot, err := outputImageEvalSymlinks(filepath.Clean(cwd))
	if err != nil {
		return appwire.OutputImage{}, false
	}
	rel, err := outputImageRel(realRoot, abs)
	if err != nil {
		return appwire.OutputImage{}, false
	}
	rel = filepath.ToSlash(rel)
	return appwire.OutputImage{
		Source:    source,
		Name:      outputImageDisplayName(abs),
		MediaType: mediaType,
		Size:      info.Size(),
		URL:       "/doc/image?session=" + url.QueryEscape(sessionID) + "&path=" + url.QueryEscape(rel),
		SHA:       imageSha(data),
		Path:      rel,
	}, true
}

func readOutputImageFile(abs string) ([]byte, os.FileInfo, bool) {
	info, err := outputImageStat(abs)
	if err != nil || !info.Mode().IsRegular() || info.Size() > outputImageMaxBytes {
		return nil, nil, false
	}
	data, err := outputImageReadFile(abs)
	if err != nil {
		return nil, nil, false
	}
	return data, info, true
}

// readOutputImageInRoot reads abs, a path fspaths.ResolveInRoot accepted for
// root, for the image routes. root may be reached through a symlink: the open
// resolves it. abs must be symlink-resolved, as ResolveInRoot returns it, since
// the open measures it against that resolved root: an unresolved abs (named
// through macOS's /var rather than /private/var, say) reads as outside and is
// refused. The open goes through root again (docOpen, i.e. openDocInRoot), so a
// symlink swapped in after the containment check cannot lead it outside root;
// the stat is of the open descriptor, so a non-regular file or one over
// outputImageMaxBytes is refused whatever the path names by then.
func readOutputImageInRoot(root, abs string) ([]byte, os.FileInfo, bool) {
	f, err := docOpen(root, abs)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close() //nolint:errcheck // read-only file; close error is not actionable
	info, err := docStat(f)
	if err != nil || !info.Mode().IsRegular() || info.Size() > outputImageMaxBytes {
		return nil, nil, false
	}
	var buf bytes.Buffer
	buf.Grow(int(info.Size()))
	if _, err := buf.ReadFrom(f); err != nil {
		return nil, nil, false
	}
	return buf.Bytes(), info, true
}

func outputImageDisplayName(path string) string {
	if base := filepath.Base(path); base != "." && base != string(filepath.Separator) {
		return base
	}
	return "image"
}
