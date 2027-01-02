package agent

import (
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/schema"
)

// ImageAttachment carries a single image attached to user input.
type ImageAttachment = admission.InputImage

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
