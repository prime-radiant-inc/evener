//go:build dst

package sim

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/dst/kernel"
)

// bigSizes lie around the limits of buffers, pages and messages.
var bigSizes = []int{4_000, 33_000, 66_000, 66_000, 140_000, 300_000, 1_100_000}

// filler is a text of n bytes.
func filler(n int) string { return strings.Repeat("lorem ipsum ", n/12+1)[:max(n, 0)] }

// known is the size of the pictures that people send again and again.
const known = 4007

// picture is an image file of about n bytes that belongs to one message.
func picture(name string, n int) []byte {
	dot := image.NewRGBA(image.Rect(0, 0, 2, 2))
	dot.Set(1, 1, color.White)
	var b bytes.Buffer
	_ = png.Encode(&b, dot)
	const end = 12 // the last chunk of the file
	chunk := []byte("tEXtComment\x00" + name + filler(n))
	out := slices.Clone(b.Bytes()[:b.Len()-end])
	out = binary.BigEndian.AppendUint32(out, uint32(len(chunk)-4))
	out = append(out, chunk...)
	out = binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(chunk))
	return append(out, b.Bytes()[b.Len()-end:]...)
}

// attachments splits a message as it stands in a plan into the text that a
// person hands over and the pictures with it: [pad n] stands for a long text
// and [image n] for a picture of n bytes.
func attachments(planned string) (text string, pictures [][]byte) {
	pad := 0
	text = bracket.ReplaceAllStringFunc(planned, func(b string) string {
		f := strings.Fields(strings.Trim(b, "[]"))
		if len(f) != 2 || f[0] != "pad" && f[0] != "image" {
			return b
		}
		n, _ := strconv.Atoi(f[1])
		if f[0] == "pad" {
			pad += n
		} else {
			name := fmt.Sprintf("%s-%d", markerOf(planned), len(pictures))
			if n == known {
				name = "known"
			}
			pictures = append(pictures, picture(name, n))
		}
		return ""
	})
	text = strings.Join(strings.Fields(text), " ")
	if len(message.FindAllString(text, 1)) == 0 {
		text += " [say]" // without any work the message would not be recognised again
	}
	if pad > 0 {
		text += "\n" + filler(pad)
	}
	return text, pictures
}

// attach puts the text and the pictures of a planned message into an action.
func attach(action map[string]any, planned string) {
	text, pictures := attachments(planned)
	action["text"] = text
	var list []any
	for i, p := range pictures {
		list = append(list, map[string]any{"name": fmt.Sprintf("picture-%d.png", i+1), "bytes": base64.StdEncoding.EncodeToString(p)})
	}
	if list != nil {
		action["images"] = list
	}
}

// inputOf is a planned message as a program sends it.
func inputOf(planned string) []any {
	text, pictures := attachments(planned)
	input := []any{map[string]any{"type": "text", "text": text}}
	for i, p := range pictures {
		input = append(input, map[string]any{"type": "image", "name": fmt.Sprintf("picture-%d.png", i+1), "mediaType": "image/png", "data": p})
	}
	return input
}

var bigWork = regexp.MustCompile(`\[(?:pad|image|fill|paper|memo|order|essay) (\d+)\]`)

// big: long texts, pictures, and commands and tools with a lot to say.
var _ = Register(&Feature{
	Name:         "big",
	ScriptWeight: 90,
	Script: func(g *generator) string {
		size := bigSizes[g.r.n(len(bigSizes))]
		if g.ordered(bigWork) > 1_000_000 { // every client goes through all of it again and again
			size = bigSizes[g.r.n(4)]
		}
		text := min(size, 300_000) // more than that no model writes, nor does it take it in
		switch g.r.n(8) {
		case 0:
			return fmt.Sprintf("pad %d", text)
		case 1, 2:
			if g.r.one(30) {
				size = known
			}
			return fmt.Sprintf("image %d", size)
		case 3:
			return fmt.Sprintf("fill %d", size)
		case 4:
			return fmt.Sprintf("paper %d", text)
		case 5:
			return fmt.Sprintf("load notes_agent_set] [memo %d", text)
		case 6:
			return fmt.Sprintf("order %d", min(size, 140_000))
		}
		return fmt.Sprintf("essay %d", text)
	},
	Model: map[string]func(t *Round, d directive){
		"fill": func(t *Round, d directive) { // a command that prints n bytes
			t.Tool("shell", map[string]any{"command": fmt.Sprintf("mark %s; fill %d; echo done-%s", t.ID(0), d.n, t.ID(0))})
		},
		"order": func(t *Round, d directive) { // a command that is n bytes long
			t.Tool("shell", map[string]any{"command": fmt.Sprintf("mark %s; true %s; echo done-%s", t.ID(0), filler(d.n), t.ID(0))})
		},
		"paper": func(t *Round, d directive) {
			t.Tool("write_file", map[string]any{"file_path": filepath.Join(kernel.Self().On.Root, "home/work", t.Marker+".txt"), "content": t.Mark + "\n" + filler(d.n)})
		},
		"memo": func(t *Round, d directive) {
			t.Tool("notes_agent_set", map[string]any{"content": "N-" + t.ID(0) + " " + filler(d.n)})
		},
		"essay": func(t *Round, d directive) {
			t.Tool("communicate", map[string]any{"content": t.Mark + " " + filler(d.n), "next": "send_and_end_turn"})
		},
	},
	Check: func(r *Runner, e *Evidence) {
		saved := map[string]bool{}
		for _, rec := range e.Records {
			for _, x := range rec.Entries {
				if x.Kind == "USER_INPUT" || x.Kind == "STEERING" {
					for _, m := range markersIn(x.Text) {
						saved[m] = true
					}
				}
			}
		}
		for _, s := range r.Sent {
			_, pictures := attachments(s.text)
			// The words that go with a fork carry no pictures, nor do a script's.
			if !saved[s.Marker] || s.Mode == "edit" || r.client(s.Client) == nil {
				continue
			}
			for _, c := range r.W.Clients {
				p := e.Shown[s.Chat][c.ID]
				if p == nil || p.HasOlder {
					continue
				}
				i := slices.IndexFunc(p.Rows, func(x Row) bool { return slices.Contains(markersIn(x.Text), s.Marker) })
				if i < 0 {
					continue
				}
				for _, pic := range pictures {
					hash := sha256.Sum256(pic)
					if name := hex.EncodeToString(hash[:8]); !slices.Contains(p.Rows[i].Images, name) {
						r.W.fault("lost", fmt.Sprintf("%s shows message %s without its picture %s (%v)", c.ID, s.Marker, name, p.Rows[i].Images))
					}
				}
			}
		}
	},
})
