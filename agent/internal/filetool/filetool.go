// Package filetool owns the workspace file operations behind read_file,
// write_file, edit_file, list_dir, grep, glob and apply_patch: the handlers,
// their argument decoding and result shaping, and registration into a tool
// registry. The owning session supplies the small capabilities each handler
// needs (read tracking, the provider-visible tool name, the advertised bundled
// file); nothing here knows the session type.
package filetool

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/pdfslice"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// ErrPagesOnNonPDF is read_file's refusal for a pages selector on a text or
// image file. It is returned before Tracker.TrackRead, so a refused read never
// satisfies read-before-write.
var ErrPagesOnNonPDF = errors.New("read_file: pages parameter is only supported for PDF files")

// Read reads one workspace file and shapes its result: an image or document
// read returns a tool.ImageResult for the vision side-channel, and a text
// read returns a tool.TextResult carrying the line facts of the read. A
// successful read is recorded through tracker.
func Read(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any, tracker Tracker) (any, error) {
	if rr, ok := env.(execenv.RichFileReader); ok {
		return readWithMeta(ctx, args, tracker, true, func(path string, offset, limit *int) (string, execenv.ReadFileMeta, error) {
			return rr.ReadFileRichCtx(ctx, path, offset, limit)
		})
	}
	if ce, ok := env.(execenv.ContextualFileReader); ok {
		return readWithMeta(ctx, args, tracker, false, func(path string, offset, limit *int) (string, execenv.ReadFileMeta, error) {
			text, err := ce.ReadFileCtx(ctx, path, offset, limit)
			return text, execenv.ReadFileMeta{}, err
		})
	}
	return readWithMeta(ctx, args, tracker, false, func(path string, offset, limit *int) (string, execenv.ReadFileMeta, error) {
		text, err := env.ReadFile(path, offset, limit)
		return text, execenv.ReadFileMeta{}, err
	})
}

// ReadWith is Read over a caller-supplied reader, so a caller can supply a
// reader that also captures what it loaded and reports the structural facts
// of a text read. ctx is threaded for the media work (image downscaling, PDF
// page slicing) that runs on the result here; the read itself already carries
// the caller's context.
func ReadWith(ctx context.Context, args map[string]any, tracker Tracker, read func(path string, offset, limit *int) (string, execenv.ReadFileMeta, error)) (any, error) {
	return readWithMeta(ctx, args, tracker, true, read)
}

func readWithMeta(ctx context.Context, args map[string]any, tracker Tracker, richMeta bool, read func(path string, offset, limit *int) (string, execenv.ReadFileMeta, error)) (any, error) {
	path := fmt.Sprint(args["file_path"])
	offset := tool.OptionalIntArg(args, "offset")
	limit := tool.OptionalIntArg(args, "limit")
	visionAsk, _ := args["vision_prompt"].(string)
	pages, _ := args["pages"].(string)
	hasPages := strings.TrimSpace(pages) != ""
	result, meta, err := read(path, offset, limit)
	if err == nil {
		// If the file is an image or document (PDF), return an
		// tool.ImageResult so the vision side-channel can process it.
		if img := tool.ParseImageResult(path, result); img != nil {
			if hasPages {
				return "", ErrPagesOnNonPDF
			}
			tracker.TrackRead(path)
			prepared, err := llm.PrepareImageForModel(img.Data)
			if err != nil {
				// Keep the malformed-raster wording the registry's own
				// post-decode check produces, so a truncated image fails
				// here exactly as it did after dispatch.
				return "", fmt.Errorf("invalid image data: %w", err)
			}
			img.Data = prepared.Data
			img.MediaType = prepared.MediaType
			if prepared.Scaled {
				scale := max(float64(prepared.OriginalWidth)/float64(prepared.Width),
					float64(prepared.OriginalHeight)/float64(prepared.Height))
				img.Text += fmt.Sprintf("\n[Image: original %dx%d, displayed at %dx%d (multiply coordinates by %.2f to map to original)]",
					prepared.OriginalWidth, prepared.OriginalHeight, prepared.Width, prepared.Height, scale)
			}
			if prepared.FlattenedFrames > 0 {
				img.Text += fmt.Sprintf("\n[Image: animated GIF with %d frames is over the image size cap; showing its first frame only]",
					prepared.FlattenedFrames)
			}
			img.Prompt = visionAsk
			return *img, nil
		}
		if doc := tool.ParseDocumentResult(path, result); doc != nil {
			sliced, from, to, totalPages, err := pdfslice.SlicePDF(ctx, doc.Data, pages)
			if err != nil {
				return "", err
			}
			tracker.TrackRead(path)
			doc.Data = sliced
			doc.ReadPages = fmt.Sprintf("%d-%d", from, to)
			doc.Text = fmt.Sprintf("[document: pdf, pages %d-%d of %d total, %d bytes, base64 data follows]",
				from, to, totalPages, len(sliced))
			doc.Prompt = visionAsk
			return *doc, nil
		}
		if hasPages {
			return "", ErrPagesOnNonPDF
		}
		tracker.TrackRead(path)
		startOffset := meta.StartLine
		if startOffset == 0 && offset != nil {
			startOffset = *offset
		}
		unnumberedTail := meta.TailMode && meta.StartLine == 0 && meta.EndLine == 0
		noLines := meta.PastEOF || (richMeta && meta.StartLine == 0 && meta.EndLine == 0 && !meta.TailMode)
		structuredContent := result
		if noLines {
			structuredContent = ""
		}
		sv := map[string]any{
			"path":      path,
			"content":   structuredContent,
			"offset":    startOffset,
			"truncated": meta.Truncated || meta.ClampedLines > 0,
			"numbered":  !unnumberedTail && !noLines,
		}
		if meta.StartLine > 0 && meta.EndLine >= meta.StartLine {
			sv["start_line"] = meta.StartLine
			sv["end_line"] = meta.EndLine
		}
		if unnumberedTail && meta.ShownLines > 0 {
			sv["header_lines"] = meta.HeaderLines
			sv["shown_lines"] = meta.ShownLines
		}
		text := tool.TextResult{
			Output:             result,
			FullOutput:         result,
			ReadStartLine:      meta.StartLine,
			ReadEndLine:        meta.EndLine,
			ReadPastEOF:        meta.PastEOF,
			ReadUnnumberedTail: unnumberedTail,
			ReadClamped:        meta.ClampedLines > 0,
			StructuredValue:    sv,
		}
		return text, nil
	}
	return result, err
}

// Write writes content to one workspace file. A successful write is recorded
// as a change, and a file that exists but was never read this session gets the
// read-before-write warning prefixed to the environment's summary.
func Write(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any, tracker Tracker) (any, error) {
	_ = ctx
	path := fmt.Sprint(args["file_path"])
	warn := tracker.ReadBeforeWriteWarning(path)
	result, err := env.WriteFile(path, fmt.Sprint(args["content"]))
	if err == nil {
		tracker.RecordChange(path, false)
		if warn != "" {
			return warn + result, nil
		}
	}
	return result, err
}

// Edit applies the call's edits to one workspace file through the
// environment's batch editor, or through its single-edit editor for one edit
// on an environment without batch support.
func Edit(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any, tracker Tracker) (any, error) {
	return EditWith(args, tracker, func(path string, edits []execenv.FileEdit) (string, error) {
		if be, ok := env.(execenv.BatchFileEditor); ok {
			return be.EditFileBatchCtx(ctx, path, edits)
		}
		if len(edits) > 1 {
			return "", errors.New("edit_file: execution environment does not support multi-edit")
		}
		e := edits[0]
		if ce, ok := env.(execenv.ContextualFileReader); ok {
			return ce.EditFileCtx(ctx, path, e.OldString, e.NewString, e.ReplaceAll)
		}
		return env.EditFile(path, e.OldString, e.NewString, e.ReplaceAll)
	})
}

// EditWith is edit_file's semantics over edit, so a caller can supply an
// editor that also changes the bytes it writes.
func EditWith(args map[string]any, tracker Tracker, edit func(path string, edits []execenv.FileEdit) (string, error)) (any, error) {
	path, ok := args["file_path"].(string)
	if !ok {
		return nil, errors.New("edit_file: file_path must be a string")
	}
	edits, err := ParseFileEdits(args)
	if err != nil {
		return nil, err
	}
	warn := tracker.ReadBeforeWriteWarning(path)
	result, err := edit(path, edits)
	if err == nil {
		tracker.RecordChange(path, false)
		if warn != "" {
			return warn + result, nil
		}
	}
	return result, err
}

// ParseFileEdits decodes edit_file's edits array into the file edits the
// shared executors apply.
func ParseFileEdits(args map[string]any) ([]execenv.FileEdit, error) {
	rawEdits, exists := args["edits"]
	if !exists || rawEdits == nil {
		return nil, errors.New("edit_file: edits is required")
	}
	items, ok := rawEdits.([]any)
	if !ok {
		return nil, errors.New("edit_file: edits must be an array")
	}
	if len(items) == 0 {
		return nil, errors.New("edit_file: edits must not be empty")
	}
	edits := make([]execenv.FileEdit, len(items))
	for i, item := range items {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			return nil, fmt.Errorf("edit_file: edits[%d] must be an object", i)
		}
		oldStr, ok := m["old_string"].(string)
		if !ok {
			return nil, fmt.Errorf("edit_file: edits[%d].old_string must be a string", i)
		}
		newStr, ok := m["new_string"].(string)
		if !ok {
			return nil, fmt.Errorf("edit_file: edits[%d].new_string must be a string", i)
		}
		var replaceAll bool
		if rawAll, hasAll := m["replace_all"]; hasAll && rawAll != nil {
			b, ok := rawAll.(bool)
			if !ok {
				return nil, fmt.Errorf("edit_file: edits[%d].replace_all must be a boolean", i)
			}
			replaceAll = b
		}
		edits[i] = execenv.FileEdit{
			OldString:  oldStr,
			NewString:  newStr,
			ReplaceAll: replaceAll,
		}
	}
	return edits, nil
}
