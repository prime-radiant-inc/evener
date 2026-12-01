package hub

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
)

// countingOutputImageRead replaces the file read behind output image
// resolution with one that records every path it is asked to read.
func countingOutputImageRead(t *testing.T) *[]string {
	t.Helper()
	original := outputImageReadFile
	reads := &[]string{}
	outputImageReadFile = func(name string) ([]byte, error) {
		*reads = append(*reads, name)
		return os.ReadFile(name)
	}
	t.Cleanup(func() { outputImageReadFile = original })
	return reads
}

func writeOutputImageFixture(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOutputImagesForToolCallPrefiltersNonImageExtensions(t *testing.T) {
	reads := countingOutputImageRead(t)
	cwd := t.TempDir()
	writeOutputImageFixture(t, cwd, "main.go", []byte("package main"))
	writeOutputImageFixture(t, cwd, "view.ts", []byte("export {}"))
	writeOutputImageFixture(t, cwd, "NOTES.MD", []byte("# notes"))

	for _, path := range []string{"main.go", "view.ts", "NOTES.MD"} {
		args := `{"file_path":"` + path + `"}`
		if got := outputImagesForToolCall("01DOC", cwd, "read_file", args, ""); len(got) != 0 {
			t.Fatalf("outputImagesForToolCall(%s)=%#v, want no images", path, got)
		}
	}
	if len(*reads) != 0 {
		t.Fatalf("outputImageReadFile read %v for non-image targets, want no reads", *reads)
	}
}

func TestOutputImagesForToolCallResolvesImageExtensionsCaseInsensitively(t *testing.T) {
	reads := countingOutputImageRead(t)
	cwd := t.TempDir()
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	jpeg := []byte{0xff, 0xd8, 0xff, 0xdb}
	webp := []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")
	writeOutputImageFixture(t, cwd, "shot.PNG", png)
	writeOutputImageFixture(t, cwd, "photo.JpEg", jpeg)
	writeOutputImageFixture(t, cwd, "anim.WebP", webp)

	for _, path := range []string{"shot.PNG", "photo.JpEg", "anim.WebP"} {
		args := `{"file_path":"` + path + `"}`
		got := outputImagesForToolCall("01DOC", cwd, "read_file", args, "")
		if len(got) != 1 {
			t.Fatalf("outputImagesForToolCall(%s)=%#v, want one image", path, got)
		}
		if got[0].URL == "" || got[0].Path != path {
			t.Fatalf("outputImagesForToolCall(%s)=%#v, want a file-backed route for the path", path, got[0])
		}
	}
	if len(*reads) != 3 {
		t.Fatalf("outputImageReadFile read %d files, want 3", len(*reads))
	}
}

// outlineThread is one completed command item carrying only outline metadata:
// its arguments are stripped, so the file path survives only in summaryTarget
// and outputImagePaths.
func outlineThread(cwd string, item appwire.ThreadItem) appwire.Thread {
	return appwire.Thread{
		ID: "01DOC", SessionID: "01DOC", CWD: cwd,
		Turns: []appwire.Turn{{ID: "turn-1", Items: []appwire.ThreadItem{item}}},
	}
}

func outlineCommandItem(tool string, meta *appwire.ThreadItemOutlineMeta) appwire.ThreadItem {
	return appwire.ThreadItem{
		Type:        "commandExecution",
		ToolName:    tool,
		Status:      appwire.TurnStatusCompleted,
		OutlineMeta: meta,
	}
}

func TestEnrichThreadFileBackedOutputImagesResolvesOutlineMetaPaths(t *testing.T) {
	reads := countingOutputImageRead(t)
	cwd := t.TempDir()
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	writeOutputImageFixture(t, cwd, "chart.png", png)
	writeOutputImageFixture(t, cwd, "other.png", png)
	writeOutputImageFixture(t, cwd, "main.go", []byte("package main"))

	item := outlineCommandItem("shell", &appwire.ThreadItemOutlineMeta{
		OutputImagePaths: []string{"chart.png", "main.go"},
	})
	got := enrichThreadFileBackedOutputImages(outlineThread(cwd, item))
	images := got.Turns[0].Items[0].OutputImages
	if len(images) != 1 || images[0].Path != "chart.png" || images[0].URL == "" {
		t.Fatalf("output images=%#v, want one file-backed descriptor for chart.png", images)
	}
	if len(*reads) != 1 {
		t.Fatalf("outputImageReadFile read %v, want only the image path", *reads)
	}
}

func TestEnrichThreadFileBackedOutputImagesResolvesOutlineSummaryTarget(t *testing.T) {
	cwd := t.TempDir()
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	writeOutputImageFixture(t, cwd, "read-shot.png", png)

	image := enrichThreadFileBackedOutputImages(outlineThread(cwd, outlineCommandItem("read_file", &appwire.ThreadItemOutlineMeta{
		SummaryTarget: "read-shot.png",
	})))
	images := image.Turns[0].Items[0].OutputImages
	if len(images) != 1 || images[0].Path != "read-shot.png" {
		t.Fatalf("output images=%#v, want the summary target resolved as an image", images)
	}

	plain := enrichThreadFileBackedOutputImages(outlineThread(cwd, outlineCommandItem("read_file", &appwire.ThreadItemOutlineMeta{
		SummaryTarget: "main.go",
	})))
	if got := plain.Turns[0].Items[0].OutputImages; len(got) != 0 {
		t.Fatalf("output images=%#v, want no image for a non-image summary target", got)
	}

	// An outline minted by a daemon before output scanning was scoped to
	// result-producing tools stores a mention from the read file's text in
	// outputImagePaths. The path was never an output of the call, and the
	// wire field keeps that contract for shell and patch results too.
	mention := enrichThreadFileBackedOutputImages(outlineThread(cwd, outlineCommandItem("read_file", &appwire.ThreadItemOutlineMeta{
		OutputImagePaths: []string{"read-shot.png"},
	})))
	if got := mention.Turns[0].Items[0].OutputImages; len(got) != 0 {
		t.Fatalf("output images=%#v, want a read_file mention dropped", got)
	}
	if got := mention.Turns[0].Items[0].OutlineMeta; got == nil || len(got.OutputImagePaths) != 0 {
		t.Fatalf("outline meta=%#v, want the read_file mention cleared off the wire", got)
	}

	// The same item's own summary target still previews the file it read.
	both := enrichThreadFileBackedOutputImages(outlineThread(cwd, outlineCommandItem("read_file", &appwire.ThreadItemOutlineMeta{
		SummaryTarget:    "read-shot.png",
		OutputImagePaths: []string{"read-shot.png"},
	})))
	if got := both.Turns[0].Items[0].OutputImages; len(got) != 1 || got[0].Path != "read-shot.png" {
		t.Fatalf("output images=%#v, want the summary target preview kept", got)
	}
}
