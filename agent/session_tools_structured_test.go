package agent

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func TestBuiltinReadTools_PopulateStructuredValueAndImageSourcePath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]string{
		"alpha.go":     "package main\n// needle one\nfunc main() {}\n",
		"sub/beta.go":  "package sub\n// needle two\n// needle three\n",
		"notes.txt":    "line1\nline2\nline3\nline4\nline5\n",
		"ctx/lines.go": "before:10:colon\nneedle match\nafter\n",
		"large.txt":    strings.Repeat("0123456789abcdef\n", 4000),
	}
	for rel, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
	}

	// Write a real valid PNG and a real valid PDF.
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.png"), pngBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile sample.png: %v", err)
	}
	pdfBytes, _ := readFileMediaPDF(t, 2)
	if err := os.WriteFile(filepath.Join(dir, "sample.pdf"), pdfBytes, 0o644); err != nil {
		t.Fatalf("WriteFile sample.pdf: %v", err)
	}

	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	reg := tool.NewRegistry()
	deps := &toolDeps{readGuard: nopReadGuard()}
	if err := registerFileTools(reg, deps); err != nil {
		t.Fatalf("registerFileTools: %v", err)
	}
	if err := registerShellTools(reg, nil, deps); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}

	t.Run("glob populates paths and truncated without changing Output", func(t *testing.T) {
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "glob1",
			Name:      "glob",
			Arguments: json.RawMessage(`{"pattern":"**/*.go"}`),
		})
		if res.IsError {
			t.Fatalf("glob error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("glob StructuredValue = %T (%#v), want map[string]any", res.StructuredValue, res.StructuredValue)
		}
		paths, ok := sv["paths"].([]string)
		if !ok {
			t.Fatalf("glob paths = %T (%#v), want []string", sv["paths"], sv["paths"])
		}
		if truncated, ok := sv["truncated"].(bool); !ok || truncated {
			t.Fatalf("glob truncated = %#v, want false", sv["truncated"])
		}
		wantOutput := strings.Join(paths, "\n")
		if res.Output != wantOutput {
			t.Fatalf("glob Output = %q, want byte-identical %q", res.Output, wantOutput)
		}
		sorted := slices.Clone(paths)
		slices.Sort(sorted)
		wantPaths := []string{
			filepath.Join(dir, "alpha.go"),
			filepath.Join(dir, filepath.FromSlash("ctx/lines.go")),
			filepath.Join(dir, filepath.FromSlash("sub/beta.go")),
		}
		if !slices.Equal(sorted, wantPaths) {
			t.Fatalf("glob paths = %v, want %v", sorted, wantPaths)
		}
	})

	t.Run("list_dir populates entries and truncated without changing Output", func(t *testing.T) {
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls1",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{}`),
		})
		if res.IsError {
			t.Fatalf("list_dir error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("list_dir StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		entries, ok := sv["entries"].([]execenv.DirEntry)
		if !ok || len(entries) == 0 {
			t.Fatalf("list_dir entries = %T (%#v), want non-empty []execenv.DirEntry", sv["entries"], sv["entries"])
		}
		if truncated, ok := sv["truncated"].(bool); !ok || truncated {
			t.Fatalf("list_dir truncated = %#v, want false", sv["truncated"])
		}

		// Paginated list_dir with limit=1 must report truncated=true.
		paged := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls2",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{"limit":1}`),
		})
		if paged.IsError {
			t.Fatalf("list_dir(limit=1) error: %s", paged.Output)
		}
		psv, ok := paged.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("list_dir(limit=1) StructuredValue = %T, want map[string]any", paged.StructuredValue)
		}
		pentries, ok := psv["entries"].([]execenv.DirEntry)
		if !ok || len(pentries) != 1 {
			t.Fatalf("list_dir(limit=1) entries = %#v, want len 1", psv["entries"])
		}
		if truncated, ok := psv["truncated"].(bool); !ok || !truncated {
			t.Fatalf("list_dir(limit=1) truncated = %#v, want true", psv["truncated"])
		}
	})

	t.Run("grep populates matches and truncated across all output modes", func(t *testing.T) {
		// 1. content mode (multi-file)
		wantRaw, err := env.Grep(t.Context(), "needle", "", "", false, execenv.DefaultGrepMaxResults, "content", 0)
		if err != nil {
			t.Fatalf("env.Grep: %v", err)
		}
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_content",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"content"}`),
		})
		if res.IsError {
			t.Fatalf("grep content error: %s", res.Output)
		}
		if res.Output != wantRaw {
			t.Fatalf("grep content Output = %q, want byte-identical %q", res.Output, wantRaw)
		}
		sv := res.StructuredValue.(map[string]any)
		matches, ok := sv["matches"].([]tool.GrepMatch)
		if !ok {
			t.Fatalf("grep matches = %T, want []tool.GrepMatch", sv["matches"])
		}
		wantMatches := []tool.GrepMatch{
			{Path: "alpha.go", Line: 2, Text: "// needle one"},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 2, Text: "needle match"},
			{Path: filepath.FromSlash("sub/beta.go"), Line: 2, Text: "// needle two"},
			{Path: filepath.FromSlash("sub/beta.go"), Line: 3, Text: "// needle three"},
		}
		if !reflect.DeepEqual(matches, wantMatches) {
			t.Fatalf("grep content matches = %#v, want %#v", matches, wantMatches)
		}
		if sv["truncated"] != false {
			t.Fatalf("grep content truncated = %#v, want false", sv["truncated"])
		}

		// 2. content mode with max_results truncation
		capped := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_cap",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","max_results":2}`),
		})
		csv := capped.StructuredValue.(map[string]any)
		if csv["truncated"] != true {
			t.Fatalf("grep capped truncated = %#v, want true", csv["truncated"])
		}
		if len(csv["matches"].([]tool.GrepMatch)) != 2 {
			t.Fatalf("grep capped len = %d, want 2", len(csv["matches"].([]tool.GrepMatch)))
		}

		// 3. single-file content mode with context_lines
		single := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_single",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","path":"ctx/lines.go","context_lines":1}`),
		})
		ssv := single.StructuredValue.(map[string]any)
		wantSingle := []tool.GrepMatch{
			{Path: "ctx/lines.go", Line: 1, Text: "before:10:colon", IsContext: true},
			{Path: "ctx/lines.go", Line: 2, Text: "needle match"},
			{Path: "ctx/lines.go", Line: 3, Text: "after", IsContext: true},
		}
		if !reflect.DeepEqual(ssv["matches"], wantSingle) {
			t.Fatalf("grep single-file matches = %#v, want %#v", ssv["matches"], wantSingle)
		}

		// 3b. multi-file content mode with context_lines where context text contains ":10:"
		multiCtx := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_multi_ctx",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle match","context_lines":1}`),
		})
		mcsv := multiCtx.StructuredValue.(map[string]any)
		wantMultiCtx := []tool.GrepMatch{
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 1, Text: "before:10:colon", IsContext: true},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 2, Text: "needle match"},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 3, Text: "after", IsContext: true},
		}
		if !reflect.DeepEqual(mcsv["matches"], wantMultiCtx) {
			t.Fatalf("grep multi-file context matches = %#v, want %#v", mcsv["matches"], wantMultiCtx)
		}

		// 4. files_with_matches mode
		fwm := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_files",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"files_with_matches"}`),
		})
		fsv := fwm.StructuredValue.(map[string]any)
		wantFiles := []tool.GrepMatch{
			{Path: "alpha.go"},
			{Path: filepath.FromSlash("ctx/lines.go")},
			{Path: filepath.FromSlash("sub/beta.go")},
		}
		if !reflect.DeepEqual(fsv["matches"], wantFiles) {
			t.Fatalf("grep files_with_matches = %#v, want %#v", fsv["matches"], wantFiles)
		}

		// 5. count mode (multi-file and single-file)
		cnt := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_count",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"count"}`),
		})
		cntSV := cnt.StructuredValue.(map[string]any)
		wantCounts := []tool.GrepMatch{
			{Path: "alpha.go", Count: 1},
			{Path: filepath.FromSlash("ctx/lines.go"), Count: 1},
			{Path: filepath.FromSlash("sub/beta.go"), Count: 2},
		}
		if !reflect.DeepEqual(cntSV["matches"], wantCounts) {
			t.Fatalf("grep count = %#v, want %#v", cntSV["matches"], wantCounts)
		}

		singleCnt := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_count_single",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","path":"sub/beta.go","output_mode":"count"}`),
		})
		scSV := singleCnt.StructuredValue.(map[string]any)
		wantSingleCnt := []tool.GrepMatch{{Path: "sub/beta.go", Count: 2}}
		if !reflect.DeepEqual(scSV["matches"], wantSingleCnt) {
			t.Fatalf("grep single count = %#v, want %#v", scSV["matches"], wantSingleCnt)
		}
	})

	t.Run("read_file text populates path, content, offset, truncated and preserves Output", func(t *testing.T) {
		wantFull, _, err := env.ReadFileRichCtx(t.Context(), "notes.txt", nil, nil)
		if err != nil {
			t.Fatalf("ReadFileRichCtx: %v", err)
		}
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_full",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"notes.txt"}`),
		})
		if res.IsError {
			t.Fatalf("read_file error: %s", res.Output)
		}
		if res.Output != wantFull {
			t.Fatalf("read_file Output = %q, want byte-identical %q", res.Output, wantFull)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("read_file StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["path"] != "notes.txt" || sv["content"] != wantFull || sv["offset"] != 1 || sv["truncated"] != false {
			t.Fatalf("read_file full StructuredValue = %#v", sv)
		}

		off, lim := 2, 2
		wantWin, _, err := env.ReadFileRichCtx(t.Context(), "notes.txt", &off, &lim)
		if err != nil {
			t.Fatalf("ReadFileRichCtx window: %v", err)
		}
		win := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_win",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"notes.txt","offset":2,"limit":2}`),
		})
		if win.Output != wantWin {
			t.Fatalf("read_file window Output = %q, want byte-identical %q", win.Output, wantWin)
		}
		wsv := win.StructuredValue.(map[string]any)
		if wsv["path"] != "notes.txt" || wsv["content"] != wantWin || wsv["offset"] != 2 || wsv["truncated"] != false {
			t.Fatalf("read_file window StructuredValue = %#v", wsv)
		}

		wantLarge, _, err := env.ReadFileRichCtx(t.Context(), "large.txt", nil, nil)
		if err != nil {
			t.Fatalf("ReadFileRichCtx large: %v", err)
		}
		large := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_large",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"large.txt"}`),
		})
		if large.Output != wantLarge {
			t.Fatalf("read_file large Output mismatch")
		}
		lsv := large.StructuredValue.(map[string]any)
		if lsv["path"] != "large.txt" || lsv["content"] != wantLarge || lsv["offset"] != 1 || lsv["truncated"] != true {
			t.Fatalf("read_file large StructuredValue truncated=%#v offset=%#v path=%#v", lsv["truncated"], lsv["offset"], lsv["path"])
		}
	})

	t.Run("read_file PNG and PDF populate ImageSourcePath", func(t *testing.T) {
		imgRes := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_png",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"sample.png"}`),
		})
		if imgRes.IsError {
			t.Fatalf("read_file PNG error: %s", imgRes.Output)
		}
		if len(imgRes.ImageData) == 0 || imgRes.ImageMediaType != "image/png" {
			t.Fatalf("PNG image fields = len:%d media:%q", len(imgRes.ImageData), imgRes.ImageMediaType)
		}
		if imgRes.ImageSourcePath != "sample.png" {
			t.Fatalf("PNG ImageSourcePath = %q, want %q", imgRes.ImageSourcePath, "sample.png")
		}

		pdfRes := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_pdf",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"sample.pdf","pages":"1-2"}`),
		})
		if pdfRes.IsError {
			t.Fatalf("read_file PDF error: %s", pdfRes.Output)
		}
		if len(pdfRes.ImageData) == 0 || pdfRes.ImageMediaType != "application/pdf" {
			t.Fatalf("PDF image fields = len:%d media:%q", len(pdfRes.ImageData), pdfRes.ImageMediaType)
		}
		if pdfRes.ImageSourcePath != "sample.pdf" {
			t.Fatalf("PDF ImageSourcePath = %q, want %q", pdfRes.ImageSourcePath, "sample.pdf")
		}
	})

	t.Run("grep_search structured rows preserve dated filenames with hyphens and context lines", func(t *testing.T) {
		datedDir := t.TempDir()
		datedBody := "line1\nline2\nbefore-ctx\nneedle-hit\nafter-ctx\nline6\n"
		if err := os.WriteFile(filepath.Join(datedDir, "report-2026-12.txt"), []byte(datedBody), 0o600); err != nil {
			t.Fatalf("write dated file: %v", err)
		}
		datedEnv := execenv.NewLocalExecutionEnvironment(datedDir)
		res := reg.ExecuteCall(t.Context(), datedEnv, llm.ToolCallData{
			ID:        "grep_dated",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle-hit","context_lines":1}`),
		})
		if res.IsError {
			t.Fatalf("grep_search error: %s", res.Output)
		}
		sv := res.StructuredValue.(map[string]any)
		matches := sv["matches"].([]tool.GrepMatch)
		want := []tool.GrepMatch{
			{Path: "report-2026-12.txt", Line: 3, Text: "before-ctx", IsContext: true},
			{Path: "report-2026-12.txt", Line: 4, Text: "needle-hit", IsContext: false},
			{Path: "report-2026-12.txt", Line: 5, Text: "after-ctx", IsContext: true},
		}
		if !reflect.DeepEqual(matches, want) {
			t.Fatalf("grep_search dated filename matches = %#v, want %#v (raw output=%q)", matches, want, res.Output)
		}
	})

	t.Run("grep_search reports truncated=true when an oversized file over 16 MiB is skipped", func(t *testing.T) {
		overDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(overDir, "small.txt"), []byte("nothing here\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		bigPath := filepath.Join(overDir, "huge.log")
		f, err := os.Create(bigPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate((16 << 20) + 4096); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("secret_only_in_huge_log\n"), 0); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		overEnv := execenv.NewLocalExecutionEnvironment(overDir)
		res := reg.ExecuteCall(t.Context(), overEnv, llm.ToolCallData{
			ID:        "grep_oversized",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"secret_only_in_huge_log"}`),
		})
		if res.IsError {
			t.Fatalf("grep oversized error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep oversized StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("grep oversized StructuredValue[truncated] = %#v, want true (output=%q)", sv["truncated"], res.Output)
		}
	})

	t.Run("read_file sets truncated=true when long lines are clamped within the window", func(t *testing.T) {
		longDir := t.TempDir()
		longLine := strings.Repeat("a", 2500) + "\n"
		if err := os.WriteFile(filepath.Join(longDir, "minified.js"), []byte(longLine), 0o600); err != nil {
			t.Fatal(err)
		}
		longEnv := execenv.NewLocalExecutionEnvironment(longDir)
		res := reg.ExecuteCall(t.Context(), longEnv, llm.ToolCallData{
			ID:        "rf_clamped_line",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"minified.js"}`),
		})
		if res.IsError {
			t.Fatalf("read_file clamped error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("read_file clamped StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("read_file clamped StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}
	})

	t.Run("grep_search bounds single matching line whose JSON encoding exceeds 2 MiB", func(t *testing.T) {
		escDir := t.TempDir()
		// 400 KiB of '<' fits easily under grep's 16 MiB file cap and 8 MiB
		// retained-output cap, but expands 6x (\u003c) to ~2.4 MiB in json.Marshal.
		body := "needle_big_json " + strings.Repeat("<", 400_000) + "\n"
		if err := os.WriteFile(filepath.Join(escDir, "escaped.txt"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		escEnv := execenv.NewLocalExecutionEnvironment(escDir)
		res := reg.ExecuteCall(t.Context(), escEnv, llm.ToolCallData{
			ID:        "grep_encoded_cap",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle_big_json","output_mode":"content"}`),
		})
		if res.IsError {
			t.Fatalf("grep encoded cap error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep encoded cap StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("grep encoded cap StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}
		matches, ok := sv["matches"].([]tool.GrepMatch)
		if !ok || len(matches) != 1 {
			t.Fatalf("grep encoded cap matches = %#v, want 1 truncated match", sv["matches"])
		}
		if matches[0].Path != "escaped.txt" || matches[0].Line != 1 {
			t.Fatalf("grep encoded cap match meta = path:%q line:%d, want escaped.txt:1", matches[0].Path, matches[0].Line)
		}
		encoded, err := json.Marshal(sv)
		if err != nil {
			t.Fatalf("json.Marshal(sv): %v", err)
		}
		if len(encoded) > maxGrepStructuredEncodedBytes {
			t.Fatalf("encoded StructuredValue len = %d, want <= %d", len(encoded), maxGrepStructuredEncodedBytes)
		}
	})
}
