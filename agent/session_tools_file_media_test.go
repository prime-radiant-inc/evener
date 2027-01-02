package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/readhistory"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/anthropic"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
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

// execRawSessionTool runs one tool call with raw JSON arguments through
// Session.execTool.
func execRawSessionTool(t *testing.T, s *Session, id, name, argsJSON string) tool.ExecResult {
	t.Helper()
	return s.execTool(context.Background(), llm.ToolCallData{
		ID: id, Name: name, Arguments: json.RawMessage(argsJSON), Type: "function",
	}, "")
}

// execReadFileArgs runs one read_file call with args through Session.execTool.
func execReadFileArgs(t *testing.T, s *Session, id string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return execRawSessionTool(t, s, id, "read_file", string(raw))
}

// read_file downscales a 3000x1500 PNG to 2000x1000 before returning it to the
// model, and its text carries the original and displayed dimensions plus the
// factor that maps displayed coordinates back to the original.
func TestReadFileDownscalesOversizedImageAndAnnotatesCoordinates(t *testing.T) {
	t.Parallel()
	original, payload := readFileMediaPNG(t, 3000, 1500)
	sess := newSession(t, withEnv(&w3sub_readFileEnv{output: payload}))
	res := execReadFileArgs(t, sess, "read-big-image", map[string]any{"file_path": "big.png"})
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
	res := execReadFileArgs(t, sess, "read-anim-gif", map[string]any{"file_path": "anim.gif"})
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
		writeTestFile(t, filepath.Join(dir, "big.pdf"), string(raw15))
		sess := newSession(t, withDir(dir))
		res := execReadFileArgs(t, sess, "read-pdf-unpaged", map[string]any{"file_path": "big.pdf"})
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
	writeTestFile(t, filepath.Join(dir, "big.pdf"), string(raw15))
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "1\tplain text\n")
	sess := newSession(t, withDir(dir))

	readPDF := func(id, pages string) tool.ExecResult {
		t.Helper()
		res := execReadFileArgs(t, sess, id, map[string]any{"file_path": "big.pdf", "pages": pages})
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

	res := execReadFileArgs(t, sess, "read-pdf-pages-on-text", map[string]any{"file_path": "notes.txt", "pages": "1-2"})
	if !res.IsError {
		t.Fatalf("pages on notes.txt succeeded with %d PDF bytes; want a clean error", len(res.ImageData))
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

	stopDrain := drainEvents(sess)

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
		return append([]events.SessionEvent(nil), stopDrain()...)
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

	execRawSessionTool(t, sess, "call_read", "read_file", `{"path":"/tmp/x"}`)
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

		execRawSessionTool(t, sess, "call_multibyte", "read_file", `{"path":"/tmp/x"}`)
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

	execRawSessionTool(t, sess, "call_write", "write_file", `{"path":"/tmp/x"}`)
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

	execRawSessionTool(t, sess, "call_shot", "screenshot", `{}`)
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

	execRawSessionTool(t, sess, "call_shell", "shell", `{}`)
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

// newFileAttachmentSession builds a session over a resolved restricted-sandbox
// environment, with the scripted adapter returned so a test can inspect the
// model requests.
func newFileAttachmentSession(t *testing.T, stateDir string, policy sandbox.SandboxPolicy, steps ...func(req llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	return newSandboxedImagePersistenceSessionWithAdapter(t, stateDir, policy, steps...)
}

// collectEvents registers the session's lossless consumer, returning the
// collected events once the drain has finished.
func recordAttachmentEvents(t *testing.T, sess *Session) func() []events.SessionEvent {
	t.Helper()
	var mu sync.Mutex
	var seen []events.SessionEvent
	drained := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		mu.Lock()
		seen = append(seen, ev)
		mu.Unlock()
	}, func() { close(drained) })
	return func() []events.SessionEvent {
		sess.Close()
		<-drained
		mu.Lock()
		defer mu.Unlock()
		return append([]events.SessionEvent(nil), seen...)
	}
}

func readFileToolCall(id, path string) llm.Response {
	return agenttest.ToolCallResponse(llm.ToolCallData{
		ID:        id,
		Name:      "read_file",
		Arguments: []byte(`{"file_path":` + strconvQuote(path) + `}`),
	})
}

func firstUserInputEvent(t *testing.T, seen []events.SessionEvent) (events.UserInputData, bool) {
	t.Helper()
	for _, ev := range seen {
		if ev.Kind != events.EventUserInput {
			continue
		}
		if data, ok := ev.Data.(events.UserInputData); ok {
			return data, true
		}
	}
	return events.UserInputData{}, false
}

func firstSteeringInjectedEvent(t *testing.T, seen []events.SessionEvent) (events.SteeringInjectedData, bool) {
	t.Helper()
	for _, ev := range seen {
		if ev.Kind != events.EventSteeringInjected {
			continue
		}
		if data, ok := ev.Data.(events.SteeringInjectedData); ok {
			return data, true
		}
	}
	return events.SteeringInjectedData{}, false
}

// attachmentManifestOf returns the machinery text part of the request's last
// user message: the manifest the model actually reads.
func attachmentManifestOf(t *testing.T, req llm.Request) string {
	t.Helper()
	for _, msg := range slices.Backward(req.Messages) {
		if msg.Role != llm.RoleUser {
			continue
		}
		if note, ok := findSystemNotificationPart(msg); ok {
			return note
		}
	}
	t.Fatalf("no user message carries an attachment manifest: %+v", req.Messages)
	return ""
}

// manifestLineFor requires the manifest to have a line naming name that pairs
// it with the marker number, media type, byte size and path. The pairing is
// what the model needs to resolve the user's "attached file N" reference; the
// line's wording is copy and is not pinned.
func manifestLineFor(t *testing.T, note, name string, marker int, want ...string) {
	t.Helper()
	if !manifestLinePaired(note, name, marker, want...) {
		t.Fatalf("manifest has no line pairing %q with marker %d and %v: %q", name, marker, want, note)
	}
}

// manifestLinePaired reports whether some manifest line names name and both
// carries every wanted field after the name and pairs the name with marker in
// the label before it. Reading the marker from the label segment keeps a digit
// inside the byte size or the stored path from standing in for it.
func manifestLinePaired(note, name string, marker int, want ...string) bool {
	for line := range strings.SplitSeq(note, "\n") {
		idx := strings.Index(line, name)
		if idx < 0 {
			continue
		}
		if !labelPairsMarker(line[:idx], marker) {
			continue
		}
		rest := line[idx:]
		paired := true
		for _, w := range want {
			if !strings.Contains(rest, w) {
				paired = false
				break
			}
		}
		if paired {
			return true
		}
	}
	return false
}

// labelPairsMarker reports whether the text before an attachment's name ends
// with the marker number as its own token ("attached file 2:"), the shape a
// composer reference like "attached file 2: report.csv" points at.
func labelPairsMarker(label string, marker int) bool {
	tokens := strings.Fields(label)
	if len(tokens) == 0 {
		return false
	}
	return strings.TrimSuffix(tokens[len(tokens)-1], ":") == strconv.Itoa(marker)
}

// TestManifestLinePairedRequiresTheMarkerLabel proves the assertion helper can
// fail: a line without the label, or labelled with another marker, never
// satisfies the pairing check, so the end-to-end test cannot pass on a digit
// that came from the byte size or the path.
func TestManifestLinePairedRequiresTheMarkerLabel(t *testing.T) {
	t.Parallel()
	const line = "attached file 3: notes.txt (text/plain, 9 bytes) at /scratch/uploads/notes.txt"
	const wantPath = "/scratch/uploads/notes.txt"
	if !manifestLinePaired(line, "notes.txt", 3, "text/plain", "9 bytes", wantPath) {
		t.Fatal("a correctly paired line did not satisfy the pairing check")
	}
	if manifestLinePaired("notes.txt (text/plain, 9 bytes) at "+wantPath, "notes.txt", 3, "9 bytes", wantPath) {
		t.Fatal("a line without the marker label satisfied the pairing check")
	}
	if manifestLinePaired(line, "notes.txt", 1, "9 bytes", wantPath) {
		t.Fatal("a line labelled marker 3 satisfied marker 1")
	}
}

// TestFileAttachmentsModelManifestPairsMarkersAndMetadata is the end-to-end
// composer contract under a restricted sandbox: two different report.csv files
// arrive with markers 1 and 2, the model's user message names both uploads
// with their marker labels, MIME types and byte sizes, read_file returns
// their exact contents, the recorded turn carries Turn.Files, the USER_INPUT
// event carries the same files, and the transcript holds no raw file bytes.
func TestFileAttachmentsModelManifestPairsMarkersAndMetadata(t *testing.T) {
	t.Parallel()
	firstData := []byte("alpha,1\nbeta,2\n")
	secondData := []byte("gamma,3\n")
	firstSize := strconv.Itoa(len(firstData)) + " bytes"
	secondSize := strconv.Itoa(len(secondData)) + " bytes"

	var paths []string
	sess, adapter := newFileAttachmentSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
		func(llm.Request) llm.Response { return readFileToolCall("read-1", paths[0]) },
		func(llm.Request) llm.Response { return readFileToolCall("read-2", paths[1]) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("compared") },
	)
	drained := recordAttachmentEvents(t, sess)

	uploadsDir := expectedUploadsDir(t, sess)
	paths = []string{
		filepath.Join(uploadsDir, "report.csv"),
		collisionPathFor(t, uploadsDir, "report.csv", secondData),
	}

	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-files-manifest",
		Input: []appwire.InputItem{
			{Type: "text", Text: "Compare (attached file 1: report.csv) and (attached file 2: report.csv)"},
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: firstData, Metadata: map[string]string{"marker": "1"}},
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: secondData, Metadata: map[string]string{"marker": "2"}},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := sess.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}

	requests := adapter.Requests()
	if len(requests) < 3 {
		t.Fatalf("provider requests = %d, want the model to read both uploads and finish", len(requests))
	}
	presented := attachmentManifestOf(t, requests[0])
	manifestLineFor(t, presented, "report.csv", 1, "text/csv", firstSize, paths[0])
	manifestLineFor(t, presented, "report.csv", 2, "text/csv", secondSize, paths[1])
	if manifestLinePaired(presented, "report.csv", 2, paths[0]) {
		t.Error("the manifest pairs marker 2 with the first upload's path")
	}
	if manifestLinePaired(presented, "report.csv", 1, paths[1]) {
		t.Error("the manifest pairs marker 1 with the second upload's path")
	}

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok {
		t.Fatalf("user turn carries no attachment manifest: %+v", turn.Message.Content)
	}
	manifestLineFor(t, note, "report.csv", 1, "text/csv", firstSize, paths[0])
	manifestLineFor(t, note, "report.csv", 2, "text/csv", secondSize, paths[1])
	if len(turn.Files) != 2 {
		t.Fatalf("turn.Files = %+v, want both uploads", turn.Files)
	}
	if turn.Files[0].Marker != 1 || turn.Files[1].Marker != 2 {
		t.Errorf("turn.Files markers = %d,%d, want 1,2", turn.Files[0].Marker, turn.Files[1].Marker)
	}

	seen := drained()
	input, ok := firstUserInputEvent(t, seen)
	if !ok {
		t.Fatal("no USER_INPUT event was published")
	}
	if len(input.Files) != 2 {
		t.Fatalf("USER_INPUT event files = %+v, want both uploads", input.Files)
	}

	if got := requestToolResult(requests[1], "read-1"); !strings.Contains(got, "alpha,1") || !strings.Contains(got, "beta,2") {
		t.Errorf("read_file result for the first upload = %q, want the exact file contents", got)
	}
	if got := requestToolResult(requests[2], "read-2"); !strings.Contains(got, "gamma,3") {
		t.Errorf("read_file result for the second upload = %q, want the exact file contents", got)
	}

	transcriptPath := sess.TranscriptPath()
	if transcriptPath == "" {
		t.Fatal("session has no transcript path")
	}
	raw, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	for _, data := range [][]byte{firstData, secondData} {
		if bytes.Contains(raw, data) {
			t.Errorf("transcript holds raw attachment bytes %q", data)
		}
	}
}

// TestFileAttachmentsFileOnlyTurnStaysOutOfUserFacingText pins that a turn
// carrying only an uploaded file records the attachment and projects no user
// text: OriginalPrompt and the activity label fall back to the filename, never
// to the machinery manifest.
func TestFileAttachmentsFileOnlyTurnStaysOutOfUserFacingText(t *testing.T) {
	t.Parallel()
	sess, _ := newFileAttachmentSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("read it") },
	)
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-file-only",
		Input: []appwire.InputItem{
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("only,file\n"), Metadata: map[string]string{"marker": "1"}},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := sess.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if len(turn.Files) != 1 {
		t.Fatalf("turn.Files = %+v, want the single upload", turn.Files)
	}
	prompt := sess.extractOriginalPrompt()
	if strings.Contains(prompt, llm.SystemNotificationOpenTag) {
		t.Fatalf("OriginalPrompt leaked the machinery manifest: %q", prompt)
	}
	if !strings.Contains(prompt, "report.csv") {
		t.Fatalf("OriginalPrompt = %q, want the uploaded filename", prompt)
	}
	label := liveActivitySessionLabel(sess)
	if strings.Contains(label, llm.SystemNotificationOpenTag) {
		t.Fatalf("activity label leaked the machinery manifest: %q", label)
	}
	if !strings.Contains(label, "report.csv") {
		t.Fatalf("activity label = %q, want the uploaded filename", label)
	}
}

// TestFileAttachmentsSteeringManifestPairsMarkers pins the steering half: a
// steering input carrying a file records Turn.Files, publishes the file on the
// STEERING_INJECTED event, and names its marker, path, MIME type and size in
// the steering turn's model manifest.
func TestFileAttachmentsSteeringManifestPairsMarkers(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	drained := recordAttachmentEvents(t, sess)

	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	data := []byte("steer me\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	msg := steeringMessage{
		Text:   "see (attached file 3: notes.txt)",
		Source: events.SteeringSourceUser,
		Files: []schema.AttachedFile{{
			Name:      "notes.txt",
			MediaType: "text/plain",
			Size:      int64(len(data)),
			Path:      path,
			Marker:    3,
		}},
	}
	if got := sess.consumeSteeringMessage(msg); got != steeringDelivered {
		t.Fatalf("consumeSteeringMessage = %v, want steeringDelivered", got)
	}

	turn := lastTurnOfKind(t, sess, schema.TurnSteering)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok {
		t.Fatalf("steering turn carries no attachment manifest: %+v", turn.Message.Content)
	}
	manifestLineFor(t, note, "notes.txt", 3, "text/plain", "9 bytes", path)
	if len(turn.Files) != 1 || turn.Files[0].Marker != 3 {
		t.Fatalf("steering turn.Files = %+v, want the marked upload", turn.Files)
	}

	injected, ok := firstSteeringInjectedEvent(t, drained())
	if !ok {
		t.Fatal("no STEERING_INJECTED event was published")
	}
	if len(injected.Files) != 1 || injected.Files[0].Name != "notes.txt" {
		t.Fatalf("STEERING_INJECTED files = %+v, want the upload", injected.Files)
	}
}

// TestFileAttachmentsQueuedPreviewNamesFiles pins the queue strip's behavior:
// a file-only queued entry renders a non-empty preview, the single-file and
// multi-file previews differ, and text still takes precedence over a file
// placeholder.
func TestFileAttachmentsQueuedPreviewNamesFiles(t *testing.T) {
	t.Parallel()
	single := queuedInput{Files: []schema.AttachedFile{{Name: "one.csv"}}}.PreviewLine()
	if single == "" {
		t.Fatal("a file-only queued entry rendered a blank preview")
	}
	multiple := queuedInput{Files: []schema.AttachedFile{{Name: "one.csv"}, {Name: "two.csv"}}}.PreviewLine()
	if multiple == "" {
		t.Fatal("a two-file queued entry rendered a blank preview")
	}
	if single == multiple {
		t.Errorf("single-file preview %q and two-file preview %q are identical, want distinct previews", single, multiple)
	}
	if got := (queuedInput{
		Text:   "please review",
		Images: []ImageAttachment{{MediaType: "image/png"}},
		Files:  []schema.AttachedFile{{Name: "one.csv"}},
	}).PreviewLine(); got != "please review" {
		t.Errorf("text-plus-attachments preview = %q, want the text to win", got)
	}
	if got := (queuedInput{
		Images: []ImageAttachment{{MediaType: "image/png"}},
		Files:  []schema.AttachedFile{{Name: "one.csv"}},
	}).PreviewLine(); got == "" {
		t.Error("an image-plus-file queued entry rendered a blank preview")
	}
}

// TestFileAttachmentsManifestDropsUnreadablePath pins the read promise: an
// upload the session's file tools cannot read is still named (marker, name,
// MIME, size) but without a path, so the model is never told to read a path
// its own tools refuse.
func TestFileAttachmentsManifestDropsUnreadablePath(t *testing.T) {
	t.Parallel()
	sess := newSandboxedImagePersistenceSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, replyStep("ok"))
	outside := filepath.Join(t.TempDir(), "outside.csv")
	files := sess.modelFacingFiles([]schema.AttachedFile{{
		Name:      "outside.csv",
		MediaType: "text/csv",
		Size:      4,
		Path:      outside,
		Marker:    1,
	}})
	if len(files) != 1 || files[0].Path != "" {
		t.Fatalf("model-facing files = %+v, want the unreadable path cleared", files)
	}
	msg := admission.BuildUserInputMessage("", nil, files)
	note, ok := findSystemNotificationPart(msg)
	if !ok || !strings.Contains(note, "outside.csv") || strings.Contains(note, outside) {
		t.Fatalf("manifest = %+v (found=%v), want the name without the unreadable path", msg, ok)
	}

	inside := filepath.Join(expectedUploadsDir(t, sess), "inside.csv")
	if err := os.MkdirAll(filepath.Dir(inside), 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
	if err := os.WriteFile(inside, []byte("data"), 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	files = sess.modelFacingFiles([]schema.AttachedFile{{Name: "inside.csv", Path: inside}})
	if len(files) != 1 || files[0].Path != inside {
		t.Fatalf("model-facing files = %+v, want the scratch upload path kept", files)
	}
}

// TestFileOnlySteerIsUserInitiatedForCopilot pins the Copilot initiator
// contract: steering a tool-using turn with a file and no prose must send
// X-Initiator: user (carrying a user-authored part beside the machinery
// manifest), while keeping file-only transcript prose empty and preserving
// X-Initiator: agent for pure tool continuations.
func TestFileOnlySteerIsUserInitiatedForCopilot(t *testing.T) {
	t.Parallel()
	file := schema.AttachedFile{
		Name:      "report.csv",
		MediaType: "text/csv",
		Size:      12,
		Path:      "/tmp/evener-1000/scratch/a/s1/uploads/report.csv",
		Marker:    1,
	}
	toolCall := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{}`)},
		}},
	})
	toolResult := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", Content: "ok"},
		}},
	})
	fileSteer := schema.NewTurn(schema.TurnSteering, admission.BuildUserInputMessage("", nil, []schema.AttachedFile{file}))
	fileSteer.Files = []schema.AttachedFile{file}

	// Stored transcript prose stays empty for a file-only turn.
	if got := apptranscript.UserFacingTextForTurn(fileSteer.Message, true); got != "" {
		t.Fatalf("UserFacingTextForTurn(file-only steer) = %q, want empty", got)
	}

	copilot := &tokenauth.Copilot{}
	checkInitiator := func(turns []schema.Turn, want string) {
		t.Helper()
		msgs := replay.Expand(turns, replay.Scope{})
		httpReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.githubcopilot.com/chat/completions", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if err := copilot.PrepareRequest(context.Background(), httpReq, nil, llm.Request{Messages: msgs}, registry.Resolved{}); err != nil {
			t.Fatalf("PrepareRequest: %v", err)
		}
		if got := httpReq.Header.Get("X-Initiator"); got != want {
			t.Fatalf("X-Initiator = %q, want %q (messages=%+v)", got, want, msgs)
		}
	}

	baseTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("inspect the repo")),
		toolCall,
		toolResult,
	}
	checkInitiator(baseTurns, "agent")
	checkInitiator(append(slices.Clone(baseTurns), fileSteer), "user")

	// The projected provider message must keep the manifest flagged as machinery
	// while adding a user-authored non-machinery part.
	projected := replay.Expand(append(slices.Clone(baseTurns), fileSteer), replay.Scope{})
	last := projected[len(projected)-1]
	var hasUserPart, hasMachineryManifest bool
	for _, part := range last.Content {
		if part.Kind == llm.ContentText && !part.Machinery && strings.TrimSpace(part.Text) != "" {
			hasUserPart = true
		}
		if part.Kind == llm.ContentText && part.Machinery && strings.Contains(part.Text, "report.csv") {
			hasMachineryManifest = true
		}
	}
	if !hasUserPart || !hasMachineryManifest {
		t.Fatalf("projected file-only steer parts = %+v, want both non-machinery user part and machinery manifest", last.Content)
	}
}

// allocatedSessionScratch provisions the same per-session scratch directory
// that the command layer exports, then returns it for calls through the real
// file-tool registry. Calling ExecCommand is intentional: SessionScratchDir is
// a reporting accessor and must not manufacture an authorization grant merely
// because a caller asks for the path.
func allocatedSessionScratch(t *testing.T, dir string) (*Session, *execenv.LocalExecutionEnvironment, string) {
	t.Helper()
	s := newSession(t, withDir(dir))
	env, ok := s.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env type %T, want *LocalExecutionEnvironment", s.env)
	}
	if _, err := env.ExecCommand(context.Background(), "true", 1000, "", nil); err != nil {
		t.Fatalf("allocate session scratch through real command path: %v", err)
	}
	scratch := env.SessionScratchDir()
	if scratch == "" {
		t.Fatal("real session did not report its allocated scratch directory")
	}
	t.Cleanup(func() {
		// Session teardown intentionally retains scratch for human inspection;
		// this fixture owns its allocation and must not leave test artifacts in
		// the shared harness scratch root.
		env.Cleanup()
		_ = os.RemoveAll(scratch)
	})
	return s, env, scratch
}

func fileToolCall(t *testing.T, s *Session, name string, args any) toolExecResult {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	res := s3cov_exec(t, s, name, string(encoded))
	return toolExecResult{isError: res.IsError, output: res.Output}
}

// toolExecResult keeps the assertions below independent of the registry's
// provider-shaped result details while still using its real ExecuteCall path.
type toolExecResult struct {
	isError bool
	output  string
}

func TestFileToolsAllowOwnAllocatedScratch(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	s, _, scratch := allocatedSessionScratch(t, workspace)
	target := filepath.Join(scratch, "probe.txt")

	write := fileToolCall(t, s, "write_file", map[string]string{
		"file_path": target,
		"content":   "before\n",
	})
	if write.isError {
		t.Fatalf("write_file must create a file in this session's allocated scratch: %s", write.output)
	}

	edit := fileToolCall(t, s, "edit_file", map[string]any{
		"file_path": target,
		"edits":     []any{map[string]any{"old_string": "before", "new_string": "after"}},
	})
	if edit.isError {
		t.Fatalf("edit_file must edit a file in this session's allocated scratch: %s", edit.output)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read edited scratch file: %v", err)
	}
	if string(got) != "after\n" {
		t.Fatalf("edited scratch content = %q, want %q", got, "after\n")
	}
}

func TestFileToolsWriteBlockedOffDenyUnallocatedAbsolutePaths(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	s, env, scratch := allocatedSessionScratch(t, workspace)
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}, sandbox.HostFacts{OS: runtime.GOOS, Home: t.TempDir()}, workspace)
	if err != nil {
		t.Fatal(err)
	}
	env.Sandbox = &policy
	ownWrite := fileToolCall(t, s, "write_file", map[string]string{"file_path": filepath.Join(scratch, "own.txt"), "content": "own scratch"})
	if ownWrite.isError {
		t.Fatalf("write-blocked own scratch write: %s", ownWrite.output)
	}
	otherRoot := t.TempDir()
	otherEnv := execenv.NewLocalExecutionEnvironment(otherRoot)
	if _, err := otherEnv.ExecCommand(context.Background(), "true", 1000, "", nil); err != nil {
		t.Fatalf("allocate other session scratch: %v", err)
	}
	otherScratch := otherEnv.SessionScratchDir()
	if otherScratch == "" || otherScratch == scratch {
		t.Fatalf("other session scratch = %q, own = %q; want distinct allocated roots", otherScratch, scratch)
	}
	t.Cleanup(func() {
		otherEnv.Cleanup()
		_ = os.RemoveAll(otherScratch)
	})
	parentFixture, err := os.MkdirTemp(filepath.Dir(scratch), "issue-368-parent-*")
	if err != nil {
		t.Fatalf("create unallocated parent fixture: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parentFixture) })

	cases := []struct {
		name   string
		target string
	}{
		{name: "arbitrary", target: filepath.Join(t.TempDir(), "issue-368-arbitrary.txt")},
		{name: "scratch-parent", target: filepath.Join(parentFixture, "issue-368-parent.txt")},
		{name: "other-session", target: filepath.Join(otherScratch, "issue-368-other.txt")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target
			write := fileToolCall(t, s, "write_file", map[string]string{
				"file_path": target,
				"content":   "must stay absent\n",
			})
			if !write.isError {
				t.Fatalf("write_file unexpectedly allowed unallocated absolute path %q", target)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("denied write changed %q: stat err=%v", target, err)
			}

			if err := os.WriteFile(target, []byte("original\n"), 0o644); err != nil {
				t.Fatalf("seed unallocated edit target: %v", err)
			}
			edit := fileToolCall(t, s, "edit_file", map[string]any{
				"file_path": target,
				"edits":     []any{map[string]any{"old_string": "original", "new_string": "must stay unchanged"}},
			})
			if !edit.isError {
				t.Fatalf("edit_file unexpectedly allowed unallocated absolute path %q", target)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("read denied edit target %q: %v", target, err)
			}
			if string(got) != "original\n" {
				t.Fatalf("denied edit changed %q to %q", target, got)
			}
		})
	}
}

func TestFileToolsDenySymlinkEscapeFromAllocatedScratch(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	s, _, scratch := allocatedSessionScratch(t, workspace)
	outside := t.TempDir()
	link := filepath.Join(scratch, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("create scratch escape symlink: %v", err)
	}

	writeTarget := filepath.Join(link, "write.txt")
	write := fileToolCall(t, s, "write_file", map[string]string{
		"file_path": writeTarget,
		"content":   "must stay absent\n",
	})
	if !write.isError {
		t.Fatalf("write_file followed scratch symlink to %q", outside)
	}
	if _, err := os.Stat(filepath.Join(outside, "write.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink-denied write changed outside target: stat err=%v", err)
	}

	editTarget := filepath.Join(outside, "edit.txt")
	if err := os.WriteFile(editTarget, []byte("original\n"), 0o644); err != nil {
		t.Fatalf("seed outside edit target: %v", err)
	}
	edit := fileToolCall(t, s, "edit_file", map[string]any{
		"file_path": filepath.Join(link, "edit.txt"),
		"edits":     []any{map[string]any{"old_string": "original", "new_string": "changed"}},
	})
	if !edit.isError {
		t.Fatalf("edit_file followed scratch symlink to %q", outside)
	}
	got, err := os.ReadFile(editTarget)
	if err != nil {
		t.Fatalf("read outside edit target: %v", err)
	}
	if string(got) != "original\n" {
		t.Fatalf("symlink-denied edit changed outside target to %q", got)
	}
}

func TestFileToolsPinAllocatedScratchAcrossRootSwap(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	s, _, scratch := allocatedSessionScratch(t, workspace)
	first := filepath.Join(scratch, "first.txt")
	write := fileToolCall(t, s, "write_file", map[string]string{
		"file_path": first,
		"content":   "before root swap\n",
	})
	if write.isError {
		t.Fatalf("initial scratch write: %s", write.output)
	}

	moved := scratch + "-moved"
	if err := os.Rename(scratch, moved); err != nil {
		t.Fatalf("move allocated scratch root: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove(scratch)
		_ = os.RemoveAll(moved)
	})
	outside := t.TempDir()
	if err := os.Symlink(outside, scratch); err != nil {
		t.Fatalf("replace scratch root with symlink: %v", err)
	}

	second := fileToolCall(t, s, "write_file", map[string]string{
		"file_path": filepath.Join(scratch, "after.txt"),
		"content":   "must stay in pinned root\n",
	})
	if second.isError {
		t.Fatalf("write through swapped scratch spelling: %s", second.output)
	}
	if _, err := os.Stat(filepath.Join(outside, "after.txt")); !os.IsNotExist(err) {
		t.Fatalf("root swap redirected write outside the allocated root: stat err=%v", err)
	}
	got, err := os.ReadFile(filepath.Join(moved, "after.txt"))
	if err != nil {
		t.Fatalf("read pinned-root write: %v", err)
	}
	if string(got) != "must stay in pinned root\n" {
		t.Fatalf("pinned-root content = %q", got)
	}
}

func TestFileToolsSandboxOffAllowExternalPaths(t *testing.T) {
	t.Parallel()
	for _, explicit := range []bool{false, true} {
		base := t.TempDir()
		workspace := filepath.Join(base, "workspace")
		if err := os.Mkdir(workspace, 0o755); err != nil {
			t.Fatal(err)
		}
		s, env, _ := allocatedSessionScratch(t, workspace)
		if explicit {
			env.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff}
		}
		for _, path := range []string{filepath.Join(base, "absolute.txt"), "../relative.txt"} {
			write := fileToolCall(t, s, "write_file", map[string]string{"file_path": path, "content": "before\n"})
			if write.isError {
				t.Fatalf("off write %q: %s", path, write.output)
			}
			edit := fileToolCall(t, s, "edit_file", map[string]any{"file_path": path, "edits": []any{map[string]any{"old_string": "before", "new_string": "after"}}})
			if edit.isError {
				t.Fatalf("off edit %q: %s", path, edit.output)
			}
			abs := path
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(workspace, path)
			}
			got, err := os.ReadFile(abs)
			if err != nil || string(got) != "after\n" {
				t.Fatalf("registry file %q = %q, %v", abs, got, err)
			}
		}
	}
}

type recordingArtifactStore struct {
	closeCount atomic.Int32
	onClose    func()
}

type fakeArtifactStore struct {
	puts   [][]byte
	ref    string
	putErr error
}

func newFakeArtifactStore() *fakeArtifactStore {
	return &fakeArtifactStore{ref: "artifact:abc"}
}

func (s *fakeArtifactStore) Put(data []byte) (string, error) {
	s.puts = append(s.puts, append([]byte(nil), data...))
	if s.putErr != nil {
		return "", s.putErr
	}
	return s.ref, nil
}

func (s *fakeArtifactStore) Open(string) (*os.File, error) {
	return nil, errors.New("not implemented")
}

func (s *fakeArtifactStore) Close() error { return nil }

func (s *recordingArtifactStore) Put([]byte) (string, error) {
	return "", errors.New("not implemented")
}

func (s *recordingArtifactStore) Open(string) (*os.File, error) {
	return nil, errors.New("not implemented")
}

func (s *recordingArtifactStore) Close() error {
	s.closeCount.Add(1)
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

func installArtifactStoreFactory(t *testing.T, factory func() (artifactStore, error)) {
	t.Helper()
	testswap.Swap(t, &sessionArtifactStoreFactory, factory)
}

func installFailingArtifactStoreFactory(t *testing.T, err error) {
	t.Helper()
	installArtifactStoreFactory(t, func() (artifactStore, error) {
		return nil, err
	})
}

func installRecordingArtifactStore(t *testing.T) *recordingArtifactStore {
	t.Helper()
	store := &recordingArtifactStore{}
	installArtifactStoreFactory(t, func() (artifactStore, error) {
		return store, nil
	})
	return store
}

func replaceRootArtifactStore(t *testing.T, root *Session, store artifactStore) {
	t.Helper()
	if root.artifactStore == nil {
		t.Fatal("root has no artifact store")
	}
	if err := root.artifactStore.Close(); err != nil {
		t.Fatalf("close original root store: %v", err)
	}
	// Keep cfg.artifactStore nil deliberately: production child wiring must copy
	// the Session field, not rely on a test-preloaded child config.
	root.artifactStore = store
	root.ownsArtifactStore = true
}

func newArtifactTestRoot(t *testing.T) *Session {
	t.Helper()
	return newSession(t,
		withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("child done") }),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			StateDir:         t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}),
	)
}

func newRecordingArtifactRoot(t *testing.T) (*Session, *recordingArtifactStore) {
	t.Helper()
	root := newArtifactTestRoot(t)
	store := &recordingArtifactStore{}
	replaceRootArtifactStore(t, root, store)
	return root, store
}

func spawnArtifactTestChild(t *testing.T, root *Session) *Session {
	t.Helper()
	childID := spawnRuntimeAgent(t, root, delegateArgs{Task: "child task"})
	child := root.getSub(childID)
	if child == nil || child.sess == nil {
		t.Fatal("production child was not tracked")
	}
	return child.sess
}

func execArtifactTool(t *testing.T, toolName, callID string, exec func() (any, error), store artifactStore) (tool.ExecResult, events.ToolCallEndData) {
	t.Helper()
	sess, stop := imageToolSession(t, toolName, exec)
	replaceRootArtifactStore(t, sess, store)
	res := sess.execTool(context.Background(), llm.ToolCallData{ID: callID, Name: toolName, Arguments: []byte(`{}`)}, "")
	return res, toolCallEndData(t, stop(), callID)
}

func artifactRestoreMeta(t *testing.T) schema.SessionMeta {
	t.Helper()
	id, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	return schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2"}
}

func artifactRestoreConfig(t *testing.T, stateDir string) RestoreSessionConfig {
	t.Helper()
	return RestoreSessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
		deferRestoreSideEffects: true,
	}
}

func newArtifactTestClient() *llm.Client {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	return client
}

// A temp dir that is gone must not cost the session its retention when the
// user cache dir can serve: the store tries the cache dir only after the temp
// dir fails, which is what a dead inherited TMPDIR produces.
func TestSessionArtifactStoreFallsBackPastADeadTempDir(t *testing.T) {
	cache := t.TempDir()
	testswap.Swap(t, &sessionArtifactStoreCacheDir, func() (string, error) { return cache, nil })
	// The first base is the process temp dir; a dead TMPDIR makes it fail.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "gone"))

	store, err := newSessionArtifactStore()
	if err != nil {
		t.Fatalf("store with a usable cache dir: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ref, err := store.Put([]byte("full output"))
	if err != nil || ref == "" {
		t.Fatalf("Put with fallback store = %q, %v", ref, err)
	}
}

// A working temp dir must not consult the cache dir at all: the cache
// filesystem may be slow or unavailable.
func TestSessionArtifactStoreDoesNotTouchTheCacheDirWhenTheTempDirWorks(t *testing.T) {
	consulted := false
	testswap.Swap(t, &sessionArtifactStoreCacheDir, func() (string, error) {
		consulted = true
		return "", errors.New("must not be consulted")
	})

	store, err := newSessionArtifactStore()
	if err != nil {
		t.Fatalf("store from a working temp dir: %v", err)
	}
	store.Close()
	if consulted {
		t.Fatal("the cache dir was resolved although the process temp dir served")
	}
}

// Every base failing is still an error, and it names both failures.
func TestSessionArtifactStoreReportsEveryBaseFailure(t *testing.T) {
	deadTemp := filepath.Join(t.TempDir(), "gone")
	deadCache := filepath.Join(t.TempDir(), "also-gone")
	t.Setenv("TMPDIR", deadTemp)
	testswap.Swap(t, &sessionArtifactStoreCacheDir, func() (string, error) { return deadCache, nil })

	store, err := newSessionArtifactStore()
	if err == nil || store != nil {
		t.Fatalf("store = %v, %v; want no store and an error", store, err)
	}
	for _, want := range []string{deadTemp, deadCache} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name the failed base %q", err, want)
		}
	}
}

// Full-output retention is best effort: Session already degrades when a Put
// fails, appending retention_failed to the tool result. Creating the store is
// the same kind of convenience, and must not turn a resumable session into a
// restore failure — a vanished temp dir is the live example.
func TestRestoreSurvivesArtifactStoreCreationFailure(t *testing.T) {
	installFailingArtifactStoreFactory(t, errors.New("temp dir is gone"))
	sess, err := RestoreSessionFromMetaWithConfig(
		newArtifactTestClient(),
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		artifactRestoreMeta(t),
		artifactRestoreConfig(t, t.TempDir()),
	)
	if err != nil {
		t.Fatalf("restore failed on artifact store creation: %v", err)
	}
	if sess.artifactStore != nil {
		t.Fatal("session kept an artifact store the factory did not return")
	}
	sess.Close()
}

// The notice must reach the client, and it must arrive after SESSION_START:
// a warning emitted during construction is lost for good. A fresh session
// proves the same degradation path the restore uses.
func TestArtifactStoreCreationFailureWarnsAfterSessionStart(t *testing.T) {
	installFailingArtifactStoreFactory(t, errors.New("temp dir is gone"))
	sess := newArtifactTestRoot(t)
	if sess.artifactStore != nil {
		t.Fatal("session kept an artifact store the factory did not return")
	}
	evs := transcriptWarningOrderingDrainAll(t, sess)

	sessionStartIdx, warningIdx := -1, -1
	for i, ev := range evs {
		switch ev.Kind {
		case events.EventSessionStart:
			if sessionStartIdx == -1 {
				sessionStartIdx = i
			}
		case events.EventWarning:
			if w, ok := ev.Data.(events.WarningData); ok &&
				w.Code == "artifact_store_unavailable" && warningIdx == -1 {
				warningIdx = i
			}
		}
	}
	if sessionStartIdx == -1 {
		t.Fatal("no SESSION_START on the stream")
	}
	if warningIdx == -1 {
		t.Fatal("no artifact_store_unavailable warning on the stream")
	}
	if warningIdx <= sessionStartIdx {
		t.Fatalf("warning (index %d) arrived before SESSION_START (index %d)", warningIdx, sessionStartIdx)
	}
}

// A delegate must share its tree's store, including when the tree has none: a
// delegate that minted its own would hand back artifact refs its root cannot
// read, and its close would delete them while the root is still live.
func TestDelegateInheritsADegradedRootsMissingStore(t *testing.T) {
	installFailingArtifactStoreFactory(t, errors.New("temp dir is gone"))
	root := newArtifactTestRoot(t)
	if root.artifactStore != nil {
		t.Fatal("root unexpectedly got a store")
	}
	// Storage recovers before the delegate starts; the delegate must still not
	// take ownership of a store of its own.
	installArtifactStoreFactory(t, func() (artifactStore, error) {
		return newFakeArtifactStore(), nil
	})

	child := spawnArtifactTestChild(t, root)
	if child.artifactStore != nil {
		t.Fatal("delegate minted its own store under a degraded root")
	}
	root.Close()
}

func TestRetainToolArtifactUsesRecoverableOutput(t *testing.T) {
	t.Parallel()
	store := newFakeArtifactStore()
	s := &Session{artifactStore: store}
	res := tool.ExecResult{
		Output:            "preview",
		FullOutput:        "event",
		RecoverableOutput: "model full",
		Truncated:         true,
	}

	ref := s.retainToolArtifact(&res)

	if ref != "artifact:abc" {
		t.Fatalf("ref = %q, want artifact:abc", ref)
	}
	if len(store.puts) != 1 || string(store.puts[0]) != "model full" {
		t.Fatalf("stored = %q, want exact recoverable output", store.puts)
	}
	if !strings.Contains(res.Output, "Full output: "+ref) {
		t.Fatalf("output = %q, want artifact handle footer", res.Output)
	}
	if !strings.Contains(res.Output, `read_transcript(transcript_ref="artifact:abc")`) {
		t.Fatalf("output = %q, want read_transcript instruction", res.Output)
	}
	if res.FullOutput != "event" {
		t.Fatalf("FullOutput = %q, want event text unchanged", res.FullOutput)
	}
}

func TestRetainToolArtifactWithNoStoreReportsFailure(t *testing.T) {
	t.Parallel()
	s := &Session{}
	res := tool.ExecResult{
		Output:            "preview",
		RecoverableOutput: "model full",
		Truncated:         true,
	}

	if ref := s.retainToolArtifact(&res); ref != "" {
		t.Fatalf("ref = %q, want no handle with no store", ref)
	}
	if !strings.Contains(res.Output, "retention_failed") {
		t.Fatalf("output = %q, want the reader told full output is missing", res.Output)
	}
}

func TestRetainToolArtifactFailureIsAvailabilityNeutralAndPreservesError(t *testing.T) {
	t.Parallel()
	store := newFakeArtifactStore()
	const sensitivePath = "/Users/operator/.evener/private/session-artifacts/model-output"
	store.putErr = &os.PathError{
		Op:   "write",
		Path: sensitivePath,
		Err:  errors.New("permission denied: storage detail secret=fixture"),
	}
	s := &Session{artifactStore: store}
	res := tool.ExecResult{
		Output:            "preview",
		FullOutput:        "event error",
		RecoverableOutput: "model error",
		Truncated:         true,
		IsError:           true,
	}

	ref := s.retainToolArtifact(&res)

	if ref != "" {
		t.Fatalf("ref = %q, want no handle after failed retention", ref)
	}
	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times after retention failure, want exactly once", len(store.puts))
	}
	if !res.IsError {
		t.Fatal("retention failure cleared tool error state")
	}
	const wantOutput = "preview\n[retention_failed: full output could not be retained]"
	if res.Output != wantOutput {
		t.Fatalf("output = %q, want stable generic warning %q", res.Output, wantOutput)
	}
	for _, unavailableClaim := range []string{"artifact:", "event stream", "Full output:", "Read with:"} {
		if strings.Contains(res.Output, unavailableClaim) {
			t.Fatalf("output = %q, must not claim unavailable output via %q", res.Output, unavailableClaim)
		}
	}
	for _, sensitiveDetail := range []string{sensitivePath, "permission denied", "storage detail", "secret=fixture"} {
		if strings.Contains(res.Output, sensitiveDetail) {
			t.Fatalf("output = %q leaked sensitive retention detail %q", res.Output, sensitiveDetail)
		}
	}
	if res.FullOutput != "event error" {
		t.Fatalf("FullOutput = %q, want original error event text", res.FullOutput)
	}
}

func TestRetainToolArtifactLeavesUntruncatedResultAlone(t *testing.T) {
	t.Parallel()
	store := newFakeArtifactStore()
	s := &Session{artifactStore: store}
	res := tool.ExecResult{
		Output:            "complete",
		FullOutput:        "complete",
		RecoverableOutput: "complete",
	}

	if ref := s.retainToolArtifact(&res); ref != "" {
		t.Fatalf("ref = %q, want no handle for untruncated output", ref)
	}
	if len(store.puts) != 0 {
		t.Fatalf("Put called %d times for untruncated output", len(store.puts))
	}
	if res.Output != "complete" {
		t.Fatalf("Output = %q, want unchanged untruncated output", res.Output)
	}
}

func TestRetainToolArtifactExecToolPublishesSplitTextResultHandle(t *testing.T) {
	t.Parallel()
	modelOutput := strings.Repeat("model text ", 2_001)
	const eventOutput = "event-facing text remains complete and separate"
	store := newFakeArtifactStore()
	res, end := execArtifactTool(t, "retain_split", "call_split", func() (any, error) {
		return tool.TextResult{Output: modelOutput, FullOutput: eventOutput}, nil
	}, store)

	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times, want once", len(store.puts))
	}
	if string(store.puts[0]) != modelOutput {
		t.Fatalf("stored split output length = %d, want exact %d-byte model output", len(store.puts[0]), len(modelOutput))
	}
	if res.FullOutput != eventOutput || end.Output != eventOutput {
		t.Fatalf("full outputs = result %q, event %q; want %q", res.FullOutput, end.Output, eventOutput)
	}
	if end.Error != "" {
		t.Fatalf("event Error = %q for successful split result", end.Error)
	}
	if end.OutputRef != "artifact:abc" {
		t.Fatalf("event OutputRef = %q, want artifact:abc", end.OutputRef)
	}
	if !strings.Contains(res.Output, "Full output: artifact:abc") {
		t.Fatalf("model Output = %q, want artifact footer", res.Output)
	}
}

func TestRetainToolArtifactExecToolPreservesErrorEvent(t *testing.T) {
	t.Parallel()
	errorOutput := "tool failed: " + strings.Repeat("error text ", 2_001)
	store := newFakeArtifactStore()
	res, end := execArtifactTool(t, "retain_error", "call_error", func() (any, error) {
		return nil, errors.New(errorOutput)
	}, store)

	if !res.IsError {
		t.Fatal("truncated error result lost IsError")
	}
	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times, want once", len(store.puts))
	}
	if string(store.puts[0]) != errorOutput {
		t.Fatalf("stored error output length = %d, want exact %d bytes", len(store.puts[0]), len(errorOutput))
	}
	// The result keeps the whole error output; the end event carries a bounded
	// excerpt plus the true byte count, so an accumulated tail wins and a cold
	// slot still renders the head.
	if res.FullOutput != errorOutput {
		t.Fatalf("full error output changed: result length %d, want %d", len(res.FullOutput), len(errorOutput))
	}
	if got := len([]rune(end.Error)); got != events.ToolEndExcerptRunes {
		t.Fatalf("end event carried %d runes, want the %d-rune excerpt", got, events.ToolEndExcerptRunes)
	}
	if !strings.HasPrefix(errorOutput, end.Error) {
		t.Fatal("the excerpt is not the head of the error output")
	}
	if end.ErrorBytes != len(errorOutput) {
		t.Fatalf("ErrorBytes=%d, want the true %d-byte length", end.ErrorBytes, len(errorOutput))
	}
	if end.Output != "" {
		t.Fatalf("event Output = %q for error result", end.Output)
	}
	if end.OutputRef != "artifact:abc" {
		t.Fatalf("event OutputRef = %q, want artifact:abc", end.OutputRef)
	}
}

func TestRetainToolArtifactExecToolRetentionFailureOmitsOutputRef(t *testing.T) {
	t.Parallel()
	modelOutput := strings.Repeat("model text ", 2_001)
	const eventOutput = "event-facing text"
	store := newFakeArtifactStore()
	store.putErr = errors.New("retention unavailable")
	res, end := execArtifactTool(t, "retain_failure", "call_failure", func() (any, error) {
		return tool.TextResult{Output: modelOutput, FullOutput: eventOutput}, nil
	}, store)

	if len(store.puts) != 1 {
		t.Fatalf("Put called %d times after common-seam retention failure, want exactly once", len(store.puts))
	}
	if end.OutputRef != "" {
		t.Fatalf("event OutputRef = %q after failed retention", end.OutputRef)
	}
	if end.Output != eventOutput || end.Error != "" {
		t.Fatalf("event payload changed after retention failure: Output=%q Error=%q", end.Output, end.Error)
	}
	if !strings.Contains(res.Output, "retention_failed") || strings.Contains(res.Output, "artifact:") {
		t.Fatalf("model Output = %q, want availability-neutral retention warning", res.Output)
	}
}

func TestSessionArtifactStoreSharedByDescendantsOnly(t *testing.T) {
	t.Parallel()
	rootA := newArtifactTestRoot(t)
	rootB := newArtifactTestRoot(t)
	child := spawnArtifactTestChild(t, rootA)
	if rootA.artifactStore != child.artifactStore {
		t.Fatal("production child did not inherit store")
	}
	if rootA.artifactStore == rootB.artifactStore {
		t.Fatal("independent roots shared store")
	}
	if !rootA.ownsArtifactStore || child.ownsArtifactStore {
		t.Fatal("wrong ownership")
	}
}

func TestSessionArtifactStoreChildCloseDoesNotCloseStore(t *testing.T) {
	t.Parallel()
	root, store := newRecordingArtifactRoot(t)
	child := spawnArtifactTestChild(t, root)

	child.Close()
	if got := store.closeCount.Load(); got != 0 {
		t.Fatalf("child close closed store %d times", got)
	}
	root.Close()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("root close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreRootCascadeClosesTrackedChildFirstAndExactlyOnce(t *testing.T) {
	t.Parallel()
	root, store := newRecordingArtifactRoot(t)
	child := spawnArtifactTestChild(t, root)
	store.onClose = func() {
		child.mu.Lock()
		defer child.mu.Unlock()
		if child.state != SessionClosed {
			t.Errorf("store closed before tracked child shutdown: state=%s", child.state)
		}
	}

	root.Close()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			root.Close()
		})
	}
	wg.Wait()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("repeated/concurrent root close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreOwnedFreshConstructorFailureClosesStore(t *testing.T) {
	store := installRecordingArtifactStore(t)
	want := errors.New("new job manager fault")
	_, err := NewSession(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sessionInitFault: func(point string) error {
				if point == "new_job_manager" {
					return want
				}
				return nil
			},
		},
	})
	if !errors.Is(err, want) {
		t.Fatalf("NewSession error = %v, want %v", err, want)
	}
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("fresh constructor failure close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreOwnedRestoredConstructorFailureClosesStore(t *testing.T) {
	store := installRecordingArtifactStore(t)
	want := errors.New("restored job manager fault")
	cfg := artifactRestoreConfig(t, t.TempDir())
	cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "builtin_agents" {
			return want
		}
		return nil
	}
	_, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), artifactRestoreMeta(t), cfg)
	if !errors.Is(err, want) {
		t.Fatalf("RestoreSession error = %v, want %v", err, want)
	}
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("restored constructor failure close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreInheritedFreshConstructorFailurePreservesStore(t *testing.T) {
	t.Parallel()
	root, store := newRecordingArtifactRoot(t)
	want := errors.New("child job manager fault")
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "new_job_manager" {
			return want
		}
		return nil
	}

	if res := root.createDelegate(context.Background(), delegateArgs{Task: "child task"}); !errors.Is(res.Err, want) {
		t.Fatalf("production child constructor error = %v, want %v", res.Err, want)
	}
	if got := store.closeCount.Load(); got != 0 {
		t.Fatalf("inherited store closed by failed child constructor %d times", got)
	}
	root.Close()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("root close count = %d, want 1", got)
	}
}

func TestSessionArtifactStoreDiscardOwnedRestoredCandidateClosesStore(t *testing.T) {
	store := installRecordingArtifactStore(t)
	candidate, err := RestoreSessionFromMetaWithConfig(newArtifactTestClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), artifactRestoreMeta(t), artifactRestoreConfig(t, t.TempDir()))
	if err != nil {
		t.Fatalf("restore candidate: %v", err)
	}
	candidate.ownsEnv = true
	candidate.discardRestoredCandidate()
	if got := store.closeCount.Load(); got != 1 {
		t.Fatalf("discard owned candidate close count = %d, want 1", got)
	}
}

func findToolDef(defs []llm.ToolDefinition, name string) (llm.ToolDefinition, bool) {
	for _, d := range defs {
		if d.Name == name {
			return d, true
		}
	}
	return llm.ToolDefinition{}, false
}

func toolProp(td llm.ToolDefinition, prop string) (map[string]any, bool) {
	if td.Parameters == nil {
		return nil, false
	}
	props, ok := td.Parameters["properties"].(map[string]any)
	if !ok {
		return nil, false
	}
	p, ok := props[prop].(map[string]any)
	return p, ok
}

// Regime 1: Anthropic Claude sees both image/png and application/pdf natively inline.
// vision_prompt is omitted from advertised properties.
func TestSessionReadFileSchema_Regime1_AnthropicClaude(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("anthropic", nil))
	prof, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("resolve claude: %v", err)
	}
	sess := newSession(t, withClient(client), withProfile(prof),
		withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); hasVisionPrompt {
		t.Fatalf("read_file advertised vision_prompt in Regime 1; def: %+v", rf)
	}

	var mr llm.ToolDefinition
	if sess.isDeferredTool("memory_read") {
		sess.mu.Lock()
		mr, ok = sess.deferredToolDefinitionLocked("memory_read")
		sess.mu.Unlock()
	} else {
		mr, ok = findToolDef(defs, "memory_read")
	}
	if !ok {
		t.Fatal("memory_read missing from both advertised and deferred definitions")
	}
	if _, hasVisionPrompt := toolProp(mr, "vision_prompt"); hasVisionPrompt {
		t.Fatalf("memory_read advertised vision_prompt in Regime 1; def: %+v", mr)
	}
}

// Regime 1: Explorer agents do not run vision side-channel calls.
func TestSessionReadFileSchema_Regime1_Explorer(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{AgentName: "explorer"}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); hasVisionPrompt {
		t.Fatalf("explorer read_file advertised vision_prompt; def: %+v", rf)
	}
}

// Regime 1: VisionModel set to off, none, or disabled disables the side-channel.
func TestSessionReadFileSchema_Regime1_VisionOff(t *testing.T) {
	t.Parallel()
	for _, setting := range []string{"off", "none", "disabled"} {
		t.Run(setting, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(newFakeErrAdapter("openai", nil))
			sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
				withConfig(SessionConfig{VisionModel: setting}))

			defs := sess.ToolDefinitions()
			rf, ok := findToolDef(defs, "read_file")
			if !ok {
				t.Fatal("read_file not advertised")
			}
			if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); hasVisionPrompt {
				t.Fatalf("read_file advertised vision_prompt when VisionModel=%q", setting)
			}
		})
	}
}

// Regime 2: OpenAI gpt-5.2 sees images natively inline, but PDFs use the side-channel.
// vision_prompt is kept in advertised properties.
func TestSessionReadFileSchema_Regime2_OpenAIGpt52(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); !hasVisionPrompt {
		t.Fatalf("read_file omitted vision_prompt in Regime 2; def: %+v", rf)
	}

	var mr llm.ToolDefinition
	if sess.isDeferredTool("memory_read") {
		sess.mu.Lock()
		mr, ok = sess.deferredToolDefinitionLocked("memory_read")
		sess.mu.Unlock()
	} else {
		mr, ok = findToolDef(defs, "memory_read")
	}
	if !ok {
		t.Fatal("memory_read missing from both advertised and deferred definitions")
	}
	if _, hasVPMR := toolProp(mr, "vision_prompt"); !hasVPMR {
		t.Fatalf("memory_read omitted vision_prompt in Regime 2; def: %+v", mr)
	}
}

// Regime 3: Text-only model keeps vision_prompt in advertised properties.
func TestSessionReadFileSchema_Regime3_TextOnlyPrimary(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2-codex")),
		withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); !hasVisionPrompt {
		t.Fatalf("read_file omitted vision_prompt in Regime 3; def: %+v", rf)
	}
}

// Regime 3: Explicitly configured VisionModel keeps vision_prompt in advertised properties.
func TestSessionReadFileSchema_Regime3_ExplicitVisionModel(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	client.Register(newFakeErrAdapter("anthropic", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{VisionModel: "anthropic/claude-x"}))

	defs := sess.ToolDefinitions()
	rf, ok := findToolDef(defs, "read_file")
	if !ok {
		t.Fatal("read_file not advertised")
	}
	if _, hasVisionPrompt := toolProp(rf, "vision_prompt"); !hasVisionPrompt {
		t.Fatalf("read_file omitted vision_prompt in Regime 3 explicit; def: %+v", rf)
	}
}

// SetModel dynamically switches regimes and updates ToolDefinitions properties.
func TestSessionReadFileSchema_SetModelDynamicSwitching(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("openai", nil))
	client.Register(newFakeErrAdapter("anthropic", nil))
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.2")),
		withConfig(SessionConfig{
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(provider.EmbeddedRegistry(), ref)
			},
		}))

	// Starts in Regime 2 (vision_prompt present)
	defs := sess.ToolDefinitions()
	rf, _ := findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); !hasVP {
		t.Fatalf("expected Regime 2 at start; def: %+v", rf)
	}

	// Switch to Claude -> Regime 1 (vision_prompt omitted)
	if err := sess.SetModel("", "anthropic/claude-opus-4-5"); err != nil {
		t.Fatalf("SetModel claude: %v", err)
	}
	defs = sess.ToolDefinitions()
	rf, _ = findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); hasVP {
		t.Fatalf("expected Regime 1 after switch to claude; def: %+v", rf)
	}

	// Switch to text-only codex -> Regime 3 (vision_prompt present)
	if err := sess.SetModel("", "openai/gpt-5.2-codex"); err != nil {
		t.Fatalf("SetModel codex: %v", err)
	}
	defs = sess.ToolDefinitions()
	rf, _ = findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); !hasVP {
		t.Fatalf("expected Regime 3 after switch to codex; def: %+v", rf)
	}

	// SetVisionModel off -> Regime 1 (vision_prompt omitted)
	if err := sess.SetVisionModel("off"); err != nil {
		t.Fatalf("SetVisionModel off: %v", err)
	}
	defs = sess.ToolDefinitions()
	rf, _ = findToolDef(defs, "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); hasVP {
		t.Fatalf("expected Regime 1 after SetVisionModel off; def: %+v", rf)
	}
}

// Critical requirement: s.reg's underlying validation schema accepts vision_prompt
// in all regimes so callers that pass it never error with additionalProperties: false.
func TestSessionReadFileSchema_RegistryValidationAcceptsVisionPromptInAllRegimes(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(newFakeErrAdapter("anthropic", nil))
	prof, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("resolve claude: %v", err)
	}
	memDir := t.TempDir()
	sess := newSession(t, withClient(client), withProfile(prof), withDir(t.TempDir()),
		withConfig(SessionConfig{MemoryStateRoot: memDir}))

	// Verify we are in Regime 1 (vision_prompt omitted from wire)
	rf, _ := findToolDef(sess.ToolDefinitions(), "read_file")
	if _, hasVP := toolProp(rf, "vision_prompt"); hasVP {
		t.Fatal("read_file should omit vision_prompt on the wire in Regime 1")
	}

	// Create test file
	tmpFile := filepath.Join(sess.env.WorkingDirectory(), "test.txt")
	if err := os.WriteFile(tmpFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Call read_file with vision_prompt via registry
	regTool := sess.reg.Get("read_file")
	if regTool == nil {
		t.Fatal("read_file not registered in s.reg")
	}
	args := map[string]any{
		"file_path":     "test.txt",
		"vision_prompt": "describe it please",
		"intent":        "Reading file for test",
	}
	if err := regTool.Schema.Validate(args); err != nil {
		t.Fatalf("s.reg schema rejected vision_prompt in Regime 1: %v", err)
	}
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "call_rf", Name: "read_file",
		Arguments: []byte(`{"file_path":"test.txt","vision_prompt":"describe it please","intent":"Reading file for test"}`),
	})
	if res.IsError {
		t.Fatalf("ExecuteCall read_file with vision_prompt failed in Regime 1: %v", res.Output)
	}

	// Call memory_read with vision_prompt via registry
	memTool := sess.reg.Get("memory_read")
	if memTool == nil {
		t.Fatal("memory_read not registered in s.reg")
	}
	memArgs := map[string]any{
		"file_path":     "MEMORY.md",
		"scope":         "personal",
		"vision_prompt": "describe it please",
		"intent":        "Reading memory for test",
	}
	if err := memTool.Schema.Validate(memArgs); err != nil {
		t.Fatalf("s.reg schema rejected memory_read vision_prompt in Regime 1: %v", err)
	}
}

func TestDefEditFile_ProviderSchemaEmission(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{tool.DefEditFile()}

	t.Run("anthropic", func(t *testing.T) {
		emitted := defs
		if sent, changed := (&anthropic.Protocol{}).EmitToolSchemas(defs, registry.Resolved{Protocol: registry.ProtocolAnthropic}); changed {
			emitted = sent
		}
		if len(emitted) != 1 || emitted[0].Name != "edit_file" {
			t.Fatalf("anthropic emitted = %+v", emitted)
		}
		props := emitted[0].Parameters["properties"].(map[string]any)
		if _, ok := props["edits"]; !ok {
			t.Fatalf("anthropic emitted missing edits: %+v", props)
		}
	})

	t.Run("google", func(t *testing.T) {
		emitted := defs
		if sent, changed := (&google.Protocol{}).EmitToolSchemas(defs, registry.Resolved{Protocol: registry.ProtocolGoogle}); changed {
			emitted = sent
		}
		if len(emitted) != 1 || emitted[0].Name != "edit_file" {
			t.Fatalf("google emitted = %+v", emitted)
		}
		props := emitted[0].Parameters["properties"].(map[string]any)
		if _, ok := props["edits"]; !ok {
			t.Fatalf("google emitted missing edits: %+v", props)
		}
	})

	t.Run("openai chatcompletions", func(t *testing.T) {
		for _, strict := range []bool{false, true} {
			row := registry.Resolved{Protocol: registry.ProtocolOpenAIChat}
			row.Caps.StrictTools = new(strict)
			emitted := defs
			if sent, changed := (&chatcompletions.Protocol{}).EmitToolSchemas(defs, row); changed {
				emitted = sent
			}
			if len(emitted) != 1 || emitted[0].Name != "edit_file" {
				t.Fatalf("chatcompletions strict=%v emitted = %+v", strict, emitted)
			}
			props := emitted[0].Parameters["properties"].(map[string]any)
			if _, ok := props["edits"]; !ok {
				t.Fatalf("chatcompletions strict=%v missing edits: %+v", strict, props)
			}
		}
	})

	t.Run("openai responses", func(t *testing.T) {
		for _, strict := range []bool{false, true} {
			row := registry.Resolved{Protocol: registry.ProtocolOpenAIResponses}
			row.Caps.StrictTools = new(strict)
			emitted := defs
			if sent, changed := (&responses.Protocol{}).EmitToolSchemas(defs, row); changed {
				emitted = sent
			}
			if len(emitted) != 1 || emitted[0].Name != "edit_file" {
				t.Fatalf("responses strict=%v emitted = %+v", strict, emitted)
			}
			props := emitted[0].Parameters["properties"].(map[string]any)
			if _, ok := props["edits"]; !ok {
				t.Fatalf("responses strict=%v missing edits: %+v", strict, props)
			}
		}
	})
}
