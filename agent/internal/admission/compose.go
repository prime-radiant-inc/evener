package admission

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// InputImage is an input image as folded queue and composition content carries
// it: the wire fields and the parsed inline marker.
type InputImage struct {
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
	Name      string `json:"name,omitempty"`
	Marker    int    `json:"marker,omitempty"`
	// Path is the session's materialized upload path when its file tools can
	// read it back. Hydrated wire items leave it empty; recorded-input
	// rendering names it in the attachment manifest, and wire encoding
	// ignores it.
	Path string `json:"-"`
}

// HydrateInput decodes stored wire items into one folded input entry. Text
// items concatenate and shift their mentions by the UTF-16 length before them;
// images keep their parsed marker, and selections keep their names in input
// order.
func HydrateInput(items []appwire.InputItem) Input[InputImage] {
	var content Input[InputImage]
	for _, item := range items {
		switch item.Type {
		case "text":
			content.VoicePresentation = appwire.CloneVoicePresentation(item.VoicePresentation)
			if len(item.Mentions) > 0 {
				offset := len(utf16.Encode([]rune(content.Text)))
				for _, mention := range item.Mentions {
					mention.Offset += offset
					content.Mentions = append(content.Mentions, mention)
				}
			}
			content.Text += item.Text
		case "image":
			content.Images = append(content.Images, InputImage{MediaType: item.MediaType, Data: append([]byte(nil), item.Data...), Name: item.Name, Marker: AttachmentMarker(item.Metadata)})
		case "skill":
			// Canonical identities only: bodies load from the recorded sources
			// at actual consumption, never from the input wire.
			content.SkillNames = append(content.SkillNames, item.Name)
		case "command":
			content.CommandNames = append(content.CommandNames, item.Name)
		}
	}
	return content
}

// BuildInput encodes folded content as canonical wire items: text, then images,
// skills, and commands. It takes ownership of content.Mentions; VoicePresentation
// and Files ride outside the encoded items.
func BuildInput(content Input[InputImage]) []appwire.InputItem {
	input := make([]appwire.InputItem, 0, 1+len(content.Images)+len(content.SkillNames))
	if content.Text != "" {
		input = append(input, appwire.InputItem{Type: "text", Text: content.Text, Mentions: content.Mentions})
	}
	for _, image := range content.Images {
		// Path is session-local presentation metadata, not a wire field.
		item := appwire.InputItem{
			Type:      "image",
			MediaType: image.MediaType,
			Data:      append([]byte(nil), image.Data...),
			Name:      image.Name,
		}
		if image.Marker > 0 {
			item.Metadata = map[string]string{"marker": strconv.Itoa(image.Marker)}
		}
		input = append(input, item)
	}
	for _, name := range content.SkillNames {
		input = append(input, appwire.InputItem{Type: "skill", Name: name})
	}
	for _, name := range content.CommandNames {
		input = append(input, appwire.InputItem{Type: "command", Name: name})
	}
	return input
}

// combineClientMutationInputsWithFiles folds FIFO-ordered queued entries and an
// optional extra draft into one steering input and attachment list. When two
// folded drafts used the same attachment marker number, the later draft's
// colliding markers are renumbered to distinct monotonic numbers across its
// prose references, pending input items, and durable schema.AttachedFile
// descriptors while preserving UTF-16 mention offsets.
func combineClientMutationInputsWithFiles(entries []mutationstore.QueueEntry, extra []appwire.InputItem, extraFiles []schema.AttachedFile) ([]appwire.InputItem, []schema.AttachedFile) {
	texts := make([]string, 0, len(entries)+1)
	var images []InputImage
	var skillNames []string
	var commandNames []string
	var mentions []appwire.InputMention
	var fileItems []appwire.InputItem
	var combinedFiles []schema.AttachedFile
	var textOffset int
	usedMarkers := make(map[int]bool)
	maxMarker := 0

	allocMarker := func(current int) int {
		if current <= 0 {
			return 0
		}
		if !usedMarkers[current] {
			usedMarkers[current] = true
			if current > maxMarker {
				maxMarker = current
			}
			return current
		}
		next := maxMarker + 1
		for usedMarkers[next] {
			next++
		}
		usedMarkers[next] = true
		maxMarker = next
		return next
	}

	appendSegment := func(content Input[InputImage], segmentFiles []schema.AttachedFile, segmentFileItems []appwire.InputItem) {
		remap := make(map[markerKey]int)

		// Assign distinct markers to this segment's images first.
		for i := range content.Images {
			oldM := content.Images[i].Marker
			if oldM > 0 {
				newM := allocMarker(oldM)
				if newM != oldM {
					remap[markerKey{kind: "image", marker: oldM}] = newM
					content.Images[i].Marker = newM
				}
			}
		}

		// Assign distinct markers to this segment's files, keeping durable
		// schema.AttachedFile descriptors and pending {type:"file"} items paired.
		filesOut := slices.Clone(segmentFiles)
		itemsOut := make([]appwire.InputItem, len(segmentFileItems))
		copy(itemsOut, segmentFileItems)
		count := max(len(filesOut), len(itemsOut))
		for i := range count {
			oldM := 0
			if i < len(filesOut) {
				oldM = filesOut[i].Marker
			}
			if oldM == 0 && i < len(itemsOut) {
				oldM = AttachmentMarker(itemsOut[i].Metadata)
			}
			if oldM <= 0 {
				continue
			}
			newM := allocMarker(oldM)
			if newM != oldM {
				remap[markerKey{kind: "file", marker: oldM}] = newM
				if i < len(filesOut) {
					filesOut[i].Marker = newM
				}
				if i < len(itemsOut) {
					meta := maps.Clone(itemsOut[i].Metadata)
					if meta == nil {
						meta = make(map[string]string, 1)
					}
					meta["marker"] = strconv.Itoa(newM)
					itemsOut[i].Metadata = meta
				}
			}
		}

		if len(remap) > 0 && content.Text != "" {
			content.Text, content.Mentions = rewriteAttachedMarkersInText(content.Text, content.Mentions, remap)
		}

		if strings.TrimSpace(content.Text) != "" {
			if len(texts) > 0 {
				textOffset += 2 // The retained text entries are joined by "\n\n".
			}
			for _, mention := range content.Mentions {
				mention.Offset += textOffset
				mentions = append(mentions, mention)
			}
			texts = append(texts, content.Text)
			textOffset += len(utf16.Encode([]rune(content.Text)))
		}
		images = append(images, content.Images...)
		skillNames = append(skillNames, content.SkillNames...)
		commandNames = append(commandNames, content.CommandNames...)
		combinedFiles = append(combinedFiles, filesOut...)
		fileItems = append(fileItems, itemsOut...)
	}

	for _, entry := range entries {
		appendSegment(HydrateInput(entry.Input), entry.Files, ClientMutationFileInputItems(entry.Files))
	}
	if len(extra) > 0 {
		appendSegment(HydrateInput(extra), extraFiles, sanitizedFileInputItems(extra))
	}
	input := BuildInput(Input[InputImage]{
		Text:         strings.Join(texts, "\n\n"),
		Mentions:     mentions,
		Images:       images,
		SkillNames:   skillNames,
		CommandNames: commandNames,
	})
	return append(input, fileItems...), combinedFiles
}

var attachedRefPattern = regexp.MustCompile(`\(attached (image|file) ([1-9][0-9]*)([:)])`)

type markerKey struct {
	kind   string
	marker int
}

// rewriteAttachedMarkersInText rewrites every "(attached <kind> <old>:" or
// "(attached <kind> <old>)" span whose (kind, old) is in remap in one left-to-
// right pass and shifts UTF-16 mention offsets past each changed span.
func rewriteAttachedMarkersInText(text string, mentions []appwire.InputMention, remap map[markerKey]int) (string, []appwire.InputMention) {
	matches := attachedRefPattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, mentions
	}
	outMentions := slices.Clone(mentions)
	var b strings.Builder
	b.Grow(len(text))
	lastByte := 0
	deltaUTF16 := 0
	for _, loc := range matches {
		kind := text[loc[2]:loc[3]]
		oldStr := text[loc[4]:loc[5]]
		oldNum, err := strconv.Atoi(oldStr)
		if err != nil {
			continue
		}
		newNum, ok := remap[markerKey{kind: kind, marker: oldNum}]
		if !ok {
			continue
		}
		newStr := strconv.Itoa(newNum)
		b.WriteString(text[lastByte:loc[4]])
		b.WriteString(newStr)
		lastByte = loc[5]

		diff := len(utf16.Encode([]rune(newStr))) - len(utf16.Encode([]rune(oldStr)))
		if diff != 0 && len(outMentions) > 0 {
			// Mentions sit in original UTF-16 coordinates; compare against the
			// end of the original marker digits before accumulating deltaUTF16.
			spanEndOrigUTF16 := len(utf16.Encode([]rune(text[:loc[5]])))
			for i := range outMentions {
				if mentions[i].Offset >= spanEndOrigUTF16 {
					outMentions[i].Offset += diff
				}
			}
			deltaUTF16 += diff
		}
	}
	_ = deltaUTF16
	if lastByte == 0 {
		return text, mentions
	}
	b.WriteString(text[lastByte:])
	return b.String(), outMentions
}

// AttachmentMarker returns the inline attachment number a wire item's marker
// metadata names, or 0 when it carries none.
func AttachmentMarker(metadata map[string]string) int {
	marker, _ := strconv.Atoi(metadata["marker"])
	return marker
}

// ClientMutationFileInputItems describes the given attachments as the
// {type:"file"} items a stored pending input carries: name, media type, and
// marker only, never bytes. The projection states each attachment's size,
// serving-host path, and content hash from the durable record.
func ClientMutationFileInputItems(files []schema.AttachedFile) []appwire.InputItem {
	if len(files) == 0 {
		return nil
	}
	items := make([]appwire.InputItem, 0, len(files))
	for _, file := range files {
		item := appwire.InputItem{Type: "file", Name: file.Name, MediaType: file.MediaType}
		if file.Marker > 0 {
			item.Metadata = map[string]string{"marker": strconv.Itoa(file.Marker)}
		}
		items = append(items, item)
	}
	return items
}

// PendingFileInputMetadata states each durable attachment's staged byte size,
// serving-host path (its existing attachment reference), and content hash on
// the pending {type:"file"} item that describes it. A client's own wire input
// drops size and local identity, so a projection echoing that input would
// leave another client's pending chip without the identity needed to fetch
// its bytes on demand. Items and attachments pair in the order they were
// staged.
func PendingFileInputMetadata(input []appwire.InputItem, files []schema.AttachedFile) {
	next := 0
	for i := range input {
		if input[i].Type != "file" {
			continue
		}
		if next == len(files) {
			break
		}
		file := files[next]
		if file.Path != "" {
			input[i].Path = file.Path
		}
		if input[i].Metadata == nil {
			input[i].Metadata = make(map[string]string, 3)
		}
		input[i].Metadata["size"] = strconv.FormatInt(file.Size, 10)
		if file.SHA != "" {
			input[i].Metadata["sha"] = file.SHA
		}
		next++
	}
}

// sanitizedFileInputItems returns copies of the {type:"file"} items in input
// with the byte and path fields cleared, so an input rebuilt from a canonical
// payload still names its attachments without carrying their bytes.
func sanitizedFileInputItems(input []appwire.InputItem) []appwire.InputItem {
	var items []appwire.InputItem
	for _, item := range input {
		if item.Type != "file" {
			continue
		}
		item.Data = nil
		item.Path = ""
		items = append(items, item)
	}
	return items
}

// UserInputFilesFromAttachments converts recorded attachments into the
// UserInputFile payload shape, returning nil when there are none.
func UserInputFilesFromAttachments(files []schema.AttachedFile) []events.UserInputFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]events.UserInputFile, 0, len(files))
	for _, file := range files {
		out = append(out, events.UserInputFile{
			Name:      file.Name,
			MediaType: file.MediaType,
			Size:      file.Size,
			SHA:       file.SHA,
			Path:      file.Path,
			Marker:    file.Marker,
		})
	}
	return out
}
