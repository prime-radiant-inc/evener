package agent

import (
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/schema"
)

// ImageAttachment carries a single image attached to user input.
// Data is the raw image bytes; JSON un/marshals it as base64.
type ImageAttachment struct {
	MediaType string `json:"media_type"`     // MIME type, e.g. "image/png"
	Data      []byte `json:"data"`           // raw image bytes (base64 in JSON)
	Name      string `json:"name,omitempty"` // original filename, when known
	// Marker is the inline attachment number the user's prose pairs this
	// image with ("attached image 2"), 0 when the client sent none. It
	// rides the queue snapshot so a restored entry keeps its pairing.
	Marker int `json:"marker,omitempty"`
	// Path is the on-disk location the session materialized these bytes to
	// under its scratch uploads, set only when the session's own file tools
	// can read it back. In-session-only metadata: clients never send it,
	// the user-input event projection does not carry it, and json:"-"
	// keeps it out of the durable queue snapshots, whose restored entries
	// must stay wire-shaped so a later build re-derives the path for the
	// machine it runs on.
	Path string `json:"-"`
}

// userInputImagesFromAttachments converts the attachments into the
// UserInputImage slice the USER_INPUT event payload expects,
// returning nil when there are no images.
func userInputImagesFromAttachments(images []ImageAttachment) []events.UserInputImage {
	if len(images) == 0 {
		return nil
	}
	out := make([]events.UserInputImage, 0, len(images))
	for _, img := range images {
		out = append(out, events.UserInputImage{
			MediaType: img.MediaType,
			Data:      img.Data,
			Name:      img.Name,
		})
	}
	return out
}

// admissionImages copies the session's attachment shape into admission's input
// image view for the recorded-input message. Bytes stay shared with the
// persisted attachments, which already own their storage.
func admissionImages(images []ImageAttachment) []admission.InputImage {
	if len(images) == 0 {
		return nil
	}
	out := make([]admission.InputImage, len(images))
	for i, img := range images {
		out[i] = admission.InputImage{
			MediaType: img.MediaType,
			Data:      img.Data,
			Name:      img.Name,
			Marker:    img.Marker,
			Path:      img.Path,
		}
	}
	return out
}

// modelFacingFiles returns the attachments as the model manifest should see
// them: an entry whose path the session's own file tools cannot read loses
// that path, so the note never promises a read the tools would refuse. The
// recorded turn keeps the full attachment.
func (s *Session) modelFacingFiles(files []schema.AttachedFile) []schema.AttachedFile {
	if len(files) == 0 || s == nil {
		return files
	}
	out := append([]schema.AttachedFile(nil), files...)
	for i := range out {
		if out[i].Path != "" && !s.fileToolsCanRead(out[i].Path) {
			out[i].Path = ""
		}
	}
	return out
}

// attachedFileSummary names a turn's attachments for a surface that needs a
// one-line identity (a title, a search string, an activity label) when the
// turn carries no prose of its own.
func attachedFileSummary(files []schema.AttachedFile) string {
	names := make([]string, 0, len(files))
	for _, file := range files {
		if name := strings.TrimSpace(file.Name); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}
