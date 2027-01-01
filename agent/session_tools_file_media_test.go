package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/readhistory"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/llm"
)

// readFileMediaImage returns the two-tone RGBA image read_file media fixtures
// encode, so a downscale has an edge to preserve.
func readFileMediaImage(width, height int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			if x < width/2 {
				img.SetRGBA(x, y, color.RGBA{R: 0x20, G: 0xA0, B: 0x40, A: 0xFF})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 0xA0, G: 0x20, B: 0x40, A: 0xFF})
			}
		}
	}
	return img
}

// readFileMediaPNG builds the oversized image payload a read_file image result
// carries: the [image: ...] envelope execenv produces followed by base64 PNG.
func readFileMediaPNG(t *testing.T, width, height int) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, readFileMediaImage(width, height)); err != nil {
		t.Fatalf("encode PNG fixture: %v", err)
	}
	return buf.Bytes(), "[image: big.png]\n" + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// read_file downscales a 3000x1500 PNG to 2000x1000 before returning it to the
// model, and its text carries the original and displayed dimensions plus the
// factor that maps displayed coordinates back to the original.
func TestReadFileDownscalesOversizedImageAndAnnotatesCoordinates(t *testing.T) {
	t.Parallel()
	original, payload := readFileMediaPNG(t, 3000, 1500)
	sess := newSession(t, withEnv(&w3sub_readFileEnv{output: payload}))
	args, err := json.Marshal(map[string]any{"file_path": "big.png"})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID: "read-big-image", Name: "read_file", Arguments: args, Type: "function",
	}, "")
	if res.IsError {
		t.Fatalf("read_file failed: %q", res.Output)
	}
	if bytes.Equal(res.ImageData, original) {
		t.Fatal("read_file returned the original 3000x1500 bytes; want downscaled bytes")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(res.ImageData))
	if err != nil {
		t.Fatalf("returned image bytes do not decode: %v", err)
	}
	if cfg.Width != 2000 || cfg.Height != 1000 {
		t.Fatalf("returned image decodes to %dx%d, want 2000x1000", cfg.Width, cfg.Height)
	}
	if llm.ImageBlockMediaType(res.ImageMediaType) == "" {
		t.Fatalf("returned media type = %q, not accepted by an image block", res.ImageMediaType)
	}
	for _, want := range []string{"3000x1500", "2000x1000", "1.50"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("result text = %q, want it to carry %q (original, displayed, scale factor)", res.Output, want)
		}
	}
}

// read_file of an animated GIF over the image byte cap returns its first frame
// as a still image instead of failing, and the text reports how many frames
// the original had.
func TestReadFileFlattensOverCapAnimatedGIF(t *testing.T) {
	t.Parallel()
	palette := make(color.Palette, 256)
	for i := range palette {
		palette[i] = color.RGBA{R: uint8(i), G: uint8(255 - i), B: uint8(i * 7), A: 0xFF}
	}
	const frames = 7
	rnd := rand.New(rand.NewSource(1))
	anim := &gif.GIF{}
	for range frames {
		frame := image.NewPaletted(image.Rect(0, 0, 1000, 1000), palette)
		for i := range frame.Pix {
			frame.Pix[i] = uint8(rnd.Uint32())
		}
		anim.Image = append(anim.Image, frame)
		anim.Delay = append(anim.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("encode animated GIF fixture: %v", err)
	}
	if buf.Len() <= llm.MaxModelImageBytes {
		t.Fatalf("fixture GIF is %d bytes, want > %d so the byte cap is the trigger", buf.Len(), llm.MaxModelImageBytes)
	}
	payload := "[image: anim.gif]\n" + base64.StdEncoding.EncodeToString(buf.Bytes())
	sess := newSession(t, withEnv(&w3sub_readFileEnv{output: payload}))
	args, err := json.Marshal(map[string]any{"file_path": "anim.gif"})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID: "read-anim-gif", Name: "read_file", Arguments: args, Type: "function",
	}, "")
	if res.IsError {
		t.Fatalf("read_file failed: %q", res.Output)
	}
	if len(res.ImageData) > llm.MaxModelImageBytes || res.ImageMediaType == "image/gif" || llm.ImageBlockMediaType(res.ImageMediaType) == "" {
		t.Fatalf("returned %d bytes of %q, want a still image within %d bytes", len(res.ImageData), res.ImageMediaType, llm.MaxModelImageBytes)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(res.ImageData))
	if err != nil || cfg.Width != 1000 || cfg.Height != 1000 {
		t.Fatalf("returned image = %dx%d, %v; want the 1000x1000 first frame", cfg.Width, cfg.Height, err)
	}
	if !regexp.MustCompile(`\b` + strconv.Itoa(frames) + `\b`).MatchString(res.Output) {
		t.Fatalf("result text = %q, want it to carry the original frame count %d", res.Output, frames)
	}
}

// readFileMediaPDF builds a valid PDF with pageCount empty pages in memory and
// returns its bytes plus the [document: ...] envelope execenv produces for a
// PDF read, so PDF tests need no external binary fixture.
func readFileMediaPDF(t *testing.T, pageCount int) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, pageCount+3)
	writeObject := func(number int, body string) {
		offsets[number] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", number, body)
	}
	writeObject(1, "<< /Type /Catalog /Pages 2 0 R >>")
	kids := make([]string, pageCount)
	for i := range kids {
		kids[i] = fmt.Sprintf("%d 0 R", i+3)
	}
	writeObject(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pageCount))
	for i := range pageCount {
		writeObject(i+3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << >> >>")
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", pageCount+3)
	buf.WriteString("0000000000 65535 f \n")
	for number := 1; number <= pageCount+2; number++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[number])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n",
		pageCount+3, xrefOffset)
	raw := buf.Bytes()
	payload := fmt.Sprintf("[document: pdf, %d bytes, base64 data follows]\n%s",
		len(raw), base64.StdEncoding.EncodeToString(raw))
	return raw, payload
}

// readFilePDFPageCount counts raw's pages through pdfcpu, so a slicing test
// proves the returned PDF's page count with a parser.
func readFilePDFPageCount(t *testing.T, raw []byte) int {
	t.Helper()
	conf, err := api.LoadConfiguration(api.ConfigurationOptions{Mode: api.ConfigurationModeStateless})
	if err != nil {
		t.Fatalf("LoadConfiguration: %v", err)
	}
	conf.ValidationMode = model.ValidationRelaxed
	count, err := api.PageCount(context.Background(), bytes.NewReader(raw), conf)
	if err != nil {
		t.Fatalf("PageCount on returned PDF: %v", err)
	}
	return count
}

// readFilePDFPages drives read_file's real handler over a document read of raw
// with the given pages selector and returns the result shape the registry hands
// to repeat tracking, plus how many times the read guard tracked the path.
func readFilePDFPages(t *testing.T, raw []byte, pages string) (tool.ExecResult, int, error) {
	t.Helper()
	payload := fmt.Sprintf("[document: pdf, %d bytes, base64 data follows]\n%s",
		len(raw), base64.StdEncoding.EncodeToString(raw))
	tracked := 0
	guard := filetool.Tracker{
		TrackRead:              func(string) { tracked++ },
		ReadBeforeWriteWarning: func(string) string { return "" },
	}
	v, err := filetool.ReadWith(context.Background(), map[string]any{
		"file_path":     "manual.pdf",
		"pages":         pages,
		"vision_prompt": "inspect",
	}, guard, func(string, *int, *int) (string, execenv.ReadFileMeta, error) {
		return payload, execenv.ReadFileMeta{}, nil
	})
	if err != nil {
		return tool.ExecResult{}, tracked, err
	}
	img, ok := v.(tool.ImageResult)
	if !ok {
		t.Fatalf("read_file(pages %q) returned %T, want tool.ImageResult", pages, v)
	}
	return tool.ExecResult{
		ToolName:          "read_file",
		CallID:            "read-pdf-" + pages,
		Output:            img.Text,
		FullOutput:        img.Text,
		RecoverableOutput: img.Text,
		ImageData:         img.Data,
		ImageMediaType:    img.MediaType,
		ImagePrompt:       img.Prompt,
		ReadPages:         img.ReadPages,
	}, tracked, nil
}

// TestReadFilePDFPagesAndRepeatTracking covers the pinned PDF slicing behavior:
// an unpaged PDF over the page limit is refused before it can reach the model,
// pages ranges slice the document, a different range on the same file is not a
// repeat, re-reading a range is, and pages on non-PDF files is refused without
// satisfying read-before-write.
func TestReadFilePDFPagesAndRepeatTracking(t *testing.T) {
	raw15, _ := readFileMediaPDF(t, 15)

	t.Run("unpaged over the page limit is refused through execTool", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "big.pdf"), raw15, 0o644); err != nil {
			t.Fatalf("write 15-page PDF: %v", err)
		}
		sess := newSession(t, withDir(dir))
		args, err := json.Marshal(map[string]any{"file_path": "big.pdf"})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		res := sess.execTool(context.Background(), llm.ToolCallData{
			ID: "read-pdf-unpaged", Name: "read_file", Arguments: args, Type: "function",
		}, "")
		if !res.IsError {
			t.Fatalf("unpaged 15-page PDF read succeeded; want the unpaged limit error")
		}
		if len(res.ImageData) != 0 {
			t.Fatalf("refused PDF read returned %d image bytes; want none", len(res.ImageData))
		}
		for _, want := range []string{"15", "10"} {
			if !strings.Contains(res.Output, want) {
				t.Fatalf("unpaged refusal = %q, want it to name %q (total pages and the limit)", res.Output, want)
			}
		}
	})

	t.Run("page ranges and repeat tracking", func(t *testing.T) {
		first, tracked, err := readFilePDFPages(t, raw15, "1-3")
		if err != nil {
			t.Fatalf("read pages 1-3: %v", err)
		}
		if tracked != 1 {
			t.Fatalf("successful PDF read tracked %d times, want 1", tracked)
		}
		if first.ReadPages != "1-3" {
			t.Fatalf("read pages 1-3 ReadPages = %q, want %q", first.ReadPages, "1-3")
		}
		if first.ImageMediaType != "application/pdf" {
			t.Fatalf("read pages 1-3 media type = %q, want application/pdf", first.ImageMediaType)
		}
		if got := readFilePDFPageCount(t, first.ImageData); got != 3 {
			t.Fatalf("read pages 1-3 returned a %d-page PDF, want 3", got)
		}

		sess := newSession(t)
		stamp := readhistory.Stamp{Size: int64(len(raw15)), ModTime: time.Unix(1_700_000_000, 0)}
		sess.noteReadFileRepeat("manual.pdf", stamp, &first)
		if first.UnchangedSinceTurn != nil {
			t.Fatal("first read of pages 1-3 was marked unchanged")
		}

		second, _, err := readFilePDFPages(t, raw15, "4-6")
		if err != nil {
			t.Fatalf("read pages 4-6: %v", err)
		}
		if second.ReadPages != "4-6" {
			t.Fatalf("read pages 4-6 ReadPages = %q, want %q", second.ReadPages, "4-6")
		}
		if got := readFilePDFPageCount(t, second.ImageData); got != 3 {
			t.Fatalf("read pages 4-6 returned a %d-page PDF, want 3", got)
		}
		sess.noteReadFileRepeat("manual.pdf", stamp, &second)
		if second.UnchangedSinceTurn != nil {
			t.Fatal("pages 4-6 was marked unchanged after pages 1-3 of the same file; want distinct ranges distinguished")
		}

		again, _, err := readFilePDFPages(t, raw15, "1-3")
		if err != nil {
			t.Fatalf("re-read pages 1-3: %v", err)
		}
		sess.noteReadFileRepeat("manual.pdf", stamp, &again)
		if again.UnchangedSinceTurn == nil {
			t.Fatal("re-reading pages 1-3 was not detected as an unchanged repeat")
		}
		if len(again.ImageData) == 0 {
			t.Fatal("repeat PDF read dropped the PDF bytes; content must always be returned")
		}
	})

}

// TestReadFilePDFPagesViaSessionExecTool proves the advertised read_file schema
// accepts pages and that Session.execTool performs PDF slicing and range-aware
// repeat tracking end to end. Task 4's direct execFileReadWith tests bypassed
// the advertised schema: pages was not a declared property, so argument repair
// dropped it before dispatch and the handler saw an unpaged read.
func TestReadFilePDFPagesViaSessionExecTool(t *testing.T) {
	raw15, _ := readFileMediaPDF(t, 15)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.pdf"), raw15, 0o644); err != nil {
		t.Fatalf("write 15-page PDF: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("1\tplain text\n"), 0o644); err != nil {
		t.Fatalf("write text fixture: %v", err)
	}
	sess := newSession(t, withDir(dir))

	readPDF := func(id, pages string) tool.ExecResult {
		t.Helper()
		args, err := json.Marshal(map[string]any{"file_path": "big.pdf", "pages": pages})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		res := sess.execTool(context.Background(), llm.ToolCallData{
			ID: id, Name: "read_file", Arguments: args, Type: "function",
		}, "")
		if res.IsError {
			t.Fatalf("read_file(pages %q) failed through Session.execTool: %q", pages, res.Output)
		}
		if len(res.ImageData) == 0 {
			t.Fatalf("read_file(pages %q) returned no PDF bytes", pages)
		}
		return res
	}

	first := readPDF("read-pdf-1-3", "1-3")
	if first.ReadPages != "1-3" {
		t.Fatalf("read pages 1-3 ReadPages = %q, want %q", first.ReadPages, "1-3")
	}
	if got := readFilePDFPageCount(t, first.ImageData); got != 3 {
		t.Fatalf("read pages 1-3 returned a %d-page PDF, want 3", got)
	}
	if first.UnchangedSinceTurn != nil {
		t.Fatal("first read of pages 1-3 was marked unchanged")
	}

	second := readPDF("read-pdf-4-6", "4-6")
	if second.ReadPages != "4-6" {
		t.Fatalf("read pages 4-6 ReadPages = %q, want %q", second.ReadPages, "4-6")
	}
	if got := readFilePDFPageCount(t, second.ImageData); got != 3 {
		t.Fatalf("read pages 4-6 returned a %d-page PDF, want 3", got)
	}
	if second.UnchangedSinceTurn != nil {
		t.Fatal("pages 4-6 was marked unchanged after pages 1-3 of the same file; want distinct ranges distinguished")
	}

	again := readPDF("read-pdf-1-3-repeat", "1-3")
	if again.UnchangedSinceTurn == nil {
		t.Fatal("re-reading pages 1-3 through Session.execTool was not detected as an unchanged repeat")
	}
	if len(again.ImageData) == 0 {
		t.Fatal("repeat PDF read dropped the PDF bytes; content must always be returned")
	}

	args, err := json.Marshal(map[string]any{"file_path": "notes.txt", "pages": "1-2"})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID: "read-pdf-pages-on-text", Name: "read_file", Arguments: args, Type: "function",
	}, "")
	if !res.IsError {
		t.Fatalf("pages on notes.txt succeeded with %d PDF bytes; want a clean error", len(res.ImageData))
	}
}

// Read_file-only sessions are told to load a bundled skill by reading its
// advertised bundled:// SKILL.md path. That path has no filesystem location, so
// read_file must serve the embedded file with ordinary read_file semantics.
func TestReadFileServesAdvertisedBundledSkill(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.reg.Remove("use_skill")
	if s.reg.Get("use_skill") != nil {
		t.Fatal("use_skill is still registered")
	}

	const source = "bundled://building-js-workbenches/SKILL.md"
	wantBytes, err := fs.ReadFile(bundled.Skills(), "building-js-workbenches/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded skill: %v", err)
	}
	res := s3cov_exec(t, s, "read_file", `{"file_path":"`+source+`"}`)
	if res.IsError {
		t.Fatalf("read_file(%s): %s", source, res.Output)
	}
	if want, _, err := execenv.RenderTextReadRich(source, wantBytes, nil, nil); err != nil {
		t.Fatalf("rendering embedded skill: %v", err)
	} else if res.Output != want {
		t.Fatalf("read_file(%s) output = %q, want %q", source, res.Output, want)
	}

	offset, limit := 1, 5
	window := s3cov_exec(t, s, "read_file", fmt.Sprintf(`{"file_path":%q,"offset":%d,"limit":%d}`, source, offset, limit))
	if window.IsError {
		t.Fatalf("read_file(%s, offset=%d, limit=%d): %s", source, offset, limit, window.Output)
	}
	wantWindow, wantMeta, err := execenv.RenderTextReadRich(source, wantBytes, &offset, &limit)
	if err != nil {
		t.Fatalf("rendering embedded skill window: %v", err)
	}
	if window.Output != wantWindow {
		t.Fatalf("read_file(%s, offset=%d, limit=%d) output = %q, want %q", source, offset, limit, window.Output, wantWindow)
	}
	if window.ReadStartLine != 1 || window.ReadEndLine != 5 {
		t.Fatalf("read_file(%s) lines = %d-%d, want 1-5", source, window.ReadStartLine, window.ReadEndLine)
	}
	if window.ReadStartLine != wantMeta.StartLine || window.ReadEndLine != wantMeta.EndLine {
		t.Fatalf("read_file(%s) lines = %d-%d, renderer lines = %d-%d", source, window.ReadStartLine, window.ReadEndLine, wantMeta.StartLine, wantMeta.EndLine)
	}
	sv, ok := window.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("read_file(%s) StructuredValue = %T, want map[string]any", source, window.StructuredValue)
	}
	if sv["start_line"] != 1 || sv["end_line"] != 5 {
		t.Fatalf("read_file(%s) structured lines = %v-%v, want 1-5", source, sv["start_line"], sv["end_line"])
	}

	// The launch prompt omits auto-disclosed guide skills, so their paths are
	// not advertised and stay outside read_file's bundled source access.
	guide := s3cov_exec(t, s, "read_file", `{"file_path":"bundled://using-code-mode/SKILL.md"}`)
	if !guide.IsError {
		t.Fatalf("read_file served an unadvertised bundled guide: %q", guide.Output)
	}
}

// A bundled skill's advertised directory also covers its companion docs. A
// read_file-only session cannot call use_skill, so the same fallback serves
// those embedded files and still rejects paths outside the skill directory.
func TestReadFileServesAdvertisedBundledCompanionDoc(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.reg.Remove("use_skill")

	const source = "bundled://doctoring-evener/references/data-model.md"
	wantBytes, err := fs.ReadFile(bundled.Skills(), "doctoring-evener/references/data-model.md")
	if err != nil {
		t.Fatalf("reading embedded companion doc: %v", err)
	}
	res := s3cov_exec(t, s, "read_file", `{"file_path":"`+source+`"}`)
	if res.IsError {
		t.Fatalf("read_file(%s): %s", source, res.Output)
	}
	if want, _, err := execenv.RenderTextReadRich(source, wantBytes, nil, nil); err != nil {
		t.Fatalf("rendering embedded companion doc: %v", err)
	} else if res.Output != want {
		t.Fatalf("read_file(%s) output = %q, want %q", source, res.Output, want)
	}

	for _, bad := range []string{
		"bundled://doctoring-evener/../using-code-mode/SKILL.md",
		"bundled://doctoring-evener/references/../../using-code-mode/SKILL.md",
		"bundled://doctoring-evener/references",
		"bundled://doctoring-evener/references/missing.md",
	} {
		res := s3cov_exec(t, s, "read_file", fmt.Sprintf(`{"file_path":%q}`, bad))
		if !res.IsError {
			t.Fatalf("read_file(%s) served a rejected path: %q", bad, res.Output)
		}
	}
}

// imageToolSession stands up a session with one registered tool whose result is
// whatever exec returns, and collects every event the session emits. Callers
// stop collection with the returned func before reading the events.
func imageToolSession(t *testing.T, toolName string, exec func() (any, error)) (*Session, func() []events.SessionEvent) {
	t.Helper()
	return newImageToolSession(t, toolName, "", exec)
}

// imageToolSessionWithState is imageToolSession with a state directory, so the
// session writes a real transcript the reload path can be run against.
func imageToolSessionWithState(t *testing.T, toolName string, exec func() (any, error)) (*Session, func() []events.SessionEvent) {
	t.Helper()
	return newImageToolSession(t, toolName, t.TempDir(), exec)
}

func newImageToolSession(t *testing.T, toolName, stateDir string, exec func() (any, error)) (*Session, func() []events.SessionEvent) {
	t.Helper()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		// explorer skips the vision side-channel; these tests are about the
		// descriptor, not about describing the image.
		AgentName: "explorer",
		StateDir:  stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	var mu sync.Mutex
	var collected []events.SessionEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		for event := range sess.Events() {
			mu.Lock()
			collected = append(collected, event)
			mu.Unlock()
		}
	}()

	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        toolName,
			Description: "fixture",
			Parameters:  map[string]any{"type": "object"},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return exec()
		},
	}); err != nil {
		t.Fatalf("Register %s: %v", toolName, err)
	}

	return sess, func() []events.SessionEvent {
		sess.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		return append([]events.SessionEvent(nil), collected...)
	}
}

// TestToolCallEndCarriesABoundedExcerptOfTheOutput is the wire contract for a
// tool result's text: the deltas carry every byte, and the end event carries
// only the excerpt a reader that missed them renders, plus the true byte
// length, so the two copies cannot both hold the whole payload.
func TestToolCallEndCarriesABoundedExcerptOfTheOutput(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("read file body\n", 4_000)
	sess, stop := imageToolSession(t, "read_file", func() (any, error) {
		return tool.TextResult{Output: full, FullOutput: full}, nil
	})

	sess.execTool(context.Background(), llm.ToolCallData{
		ID: "call_read", Name: "read_file", Arguments: json.RawMessage(`{"path":"/tmp/x"}`), Type: "function",
	}, "")
	collected := stop()

	var streamed strings.Builder
	for _, event := range collected {
		if delta, ok := event.Data.(events.ToolCallOutputDeltaData); ok && delta.CallID == "call_read" {
			streamed.WriteString(delta.Delta)
		}
	}
	if streamed.String() != full {
		t.Fatalf("deltas carried %d bytes, want the whole %d-byte output", streamed.Len(), len(full))
	}

	data := toolCallEndData(t, collected, "call_read")
	if got := len([]rune(data.Output)); got != events.ToolEndExcerptRunes {
		t.Fatalf("end event carried %d runes, want the %d-rune excerpt", got, events.ToolEndExcerptRunes)
	}
	if data.OutputBytes != len(full) {
		t.Fatalf("OutputBytes=%d, want the true %d-byte length", data.OutputBytes, len(full))
	}
	if !strings.HasPrefix(full, data.Output) {
		t.Fatal("the excerpt is not the head of the output the deltas streamed")
	}

	// A delta boundary must not fall inside a rune. JSON encoding turns an
	// invalid fragment into replacement characters, and the end event carries
	// only an excerpt, so a split delta is lost for good. Reassemble from the
	// encoded bytes, since that is where the damage appears.
	t.Run("multibyte", func(t *testing.T) {
		t.Parallel()
		multibyte := strings.Repeat("€", 2_000) // 6,000 bytes: the first 4,000-byte boundary lands mid-rune
		sess, stop := imageToolSession(t, "read_file", func() (any, error) {
			return tool.TextResult{Output: multibyte, FullOutput: multibyte}, nil
		})

		sess.execTool(context.Background(), llm.ToolCallData{
			ID: "call_multibyte", Name: "read_file", Arguments: json.RawMessage(`{"path":"/tmp/x"}`), Type: "function",
		}, "")
		collected := stop()

		var streamed strings.Builder
		for _, event := range collected {
			delta, ok := event.Data.(events.ToolCallOutputDeltaData)
			if !ok || delta.CallID != "call_multibyte" {
				continue
			}
			encoded, err := json.Marshal(delta.Delta)
			if err != nil {
				t.Fatalf("marshal delta: %v", err)
			}
			var decoded string
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatalf("unmarshal delta: %v", err)
			}
			streamed.WriteString(decoded)
		}
		if got := streamed.String(); got != multibyte {
			t.Fatalf("reassembled deltas carried %d runes, want the whole %d-rune output; %d replacement characters",
				len([]rune(got)), len([]rune(multibyte)), strings.Count(got, "\uFFFD"))
		}
	})
}

// TestToolCallEndSendsAShortOutputWhole keeps the single-copy guarantee from
// costing a short result its text: a text within the excerpt bound arrives
// whole and states no length, so no reader has to reassemble it.
func TestToolCallEndSendsAShortOutputWhole(t *testing.T) {
	t.Parallel()
	sess, stop := imageToolSession(t, "write_file", func() (any, error) {
		return tool.TextResult{Output: "wrote 12 bytes", FullOutput: "wrote 12 bytes"}, nil
	})

	sess.execTool(context.Background(), llm.ToolCallData{
		ID: "call_write", Name: "write_file", Arguments: json.RawMessage(`{"path":"/tmp/x"}`), Type: "function",
	}, "")
	data := toolCallEndData(t, stop(), "call_write")

	if data.Output != "wrote 12 bytes" {
		t.Fatalf("Output=%q, want the whole text", data.Output)
	}
	if data.OutputBytes != 0 {
		t.Fatalf("OutputBytes=%d, want 0 so its presence means an excerpt", data.OutputBytes)
	}
}

func toolCallEndData(t *testing.T, collected []events.SessionEvent, callID string) events.ToolCallEndData {
	t.Helper()
	for _, event := range collected {
		if event.Kind != events.EventToolCallEnd {
			continue
		}
		data, ok := event.Data.(events.ToolCallEndData)
		if !ok {
			t.Fatalf("TOOL_CALL_END data is %T, want events.ToolCallEndData", event.Data)
		}
		if data.CallID == callID {
			return data
		}
	}
	t.Fatalf("no TOOL_CALL_END for call %q in %d events", callID, len(collected))
	return events.ToolCallEndData{}
}

// TestToolCallEndCarriesTheToolResultImage is the live half of the fix: a tool
// that hands back image bytes has to say so on the event, or a reader watching
// the session stream has no way to know the image exists until the session is
// read back off disk (kata 2fxm).
func TestToolCallEndCarriesTheToolResultImage(t *testing.T) {
	t.Parallel()
	webp := validWebPFixture(t)
	sess, stop := imageToolSession(t, "screenshot", func() (any, error) {
		return tool.ImageResult{Text: "captured", Data: webp, MediaType: "image/webp"}, nil
	})

	sess.execTool(context.Background(), llm.ToolCallData{
		ID: "call_shot", Name: "screenshot", Arguments: json.RawMessage(`{}`), Type: "function",
	}, "")
	data := toolCallEndData(t, stop(), "call_shot")

	if len(data.OutputImages) != 1 {
		t.Fatalf("OutputImages=%+v, want one descriptor for the returned bytes", data.OutputImages)
	}
	sum := sha256.Sum256(webp)
	want := events.OutputImage{
		Source:    "tool-result",
		Name:      "screenshot",
		MediaType: "image/webp",
		Size:      int64(len(webp)),
		SHA:       hex.EncodeToString(sum[:]),
	}
	if data.OutputImages[0] != want {
		t.Fatalf("OutputImages[0]=%+v, want %+v", data.OutputImages[0], want)
	}
}

// TestToolCallEndCarriesNoImageForAByteLessResult keeps the descriptor honest:
// every tool call would otherwise announce an image nothing can serve.
func TestToolCallEndCarriesNoImageForAByteLessResult(t *testing.T) {
	t.Parallel()
	sess, stop := imageToolSession(t, "shell", func() (any, error) {
		return tool.TextResult{Output: "no image here", FullOutput: "no image here"}, nil
	})

	sess.execTool(context.Background(), llm.ToolCallData{
		ID: "call_shell", Name: "shell", Arguments: json.RawMessage(`{}`), Type: "function",
	}, "")
	if data := toolCallEndData(t, stop(), "call_shell"); len(data.OutputImages) != 0 {
		t.Fatalf("OutputImages=%+v, want none for a result with no bytes", data.OutputImages)
	}
}

// TestLiveToolResultImageMatchesItsReloadedProjection is the no-two-sources-of-
// truth guard at session level: one real session runs an image-returning tool,
// and the descriptor it streamed live is compared against the one projected
// from the transcript it wrote. A reader watching the session and a reader
// opening it later must be told the same thing about the same bytes.
func TestLiveToolResultImageMatchesItsReloadedProjection(t *testing.T) {
	t.Parallel()
	png := agenttest.PNG(t)
	sess, stop := imageToolSessionWithState(t, "screenshot", func() (any, error) {
		return tool.ImageResult{Text: "captured", Data: png, MediaType: "image/png"}, nil
	})

	call := llm.ToolCallData{ID: "call_shot", Name: "screenshot", Arguments: json.RawMessage(`{}`), Type: "function"}
	res := sess.execTool(context.Background(), call, "")
	if err := sess.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tool.ExecResult{res}); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}
	transcriptPath := sess.TranscriptPath()
	if transcriptPath == "" {
		t.Fatal("session has no transcript; the fixture did not enable state persistence")
	}
	live := toolCallEndData(t, stop(), "call_shot").OutputImages
	if len(live) != 1 {
		t.Fatalf("live OutputImages=%+v, want one descriptor", live)
	}

	proj, err := apptranscript.ItemTurnProjectionFromFile(transcriptPath, 128<<20, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, turnIndex, turn, apptranscript.NewToolCallRegistry(), nil, apptranscript.ToolResultOutputImages)
		return items
	})
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	var reloaded []appwire.OutputImage
	for _, turn := range proj.Turns {
		for _, item := range turn.Items {
			if item.CallID == "call_shot" && len(item.OutputImages) > 0 {
				reloaded = item.OutputImages
			}
		}
	}
	if len(reloaded) != 1 {
		t.Fatalf("reloaded OutputImages=%+v, want one descriptor projected from the transcript", reloaded)
	}
	want := appwire.OutputImage{
		Source: live[0].Source, Name: live[0].Name, MediaType: live[0].MediaType,
		Size: live[0].Size, URL: live[0].URL, SHA: live[0].SHA, Path: live[0].Path,
	}
	if reloaded[0] != want {
		t.Fatalf("reloaded descriptor=%+v, live descriptor=%+v", reloaded[0], want)
	}
}
