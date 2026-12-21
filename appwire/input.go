package appwire

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// MaxFileInputBytes bounds the raw bytes of one {type:"file"} input item.
// The hub enforces the same per-file ceiling before dispatch; AppWire holds
// it here so a caller that reaches a daemon directly cannot bypass it.
const MaxFileInputBytes = 20 << 20

func (p TurnStartParams) EffectiveInput() []InputItem {
	return p.Input
}

func (p ThreadStartParams) EffectiveInput() []InputItem {
	return p.Input
}

func (p TurnStartParams) TargetRef() string {
	return p.ThreadID
}

func (p TurnSteerParams) EffectiveInput() []InputItem {
	return p.Input
}

func (p TurnSteerParams) TargetRef() string {
	return p.ThreadID
}

func (p TurnInterruptParams) TargetRef() string {
	return p.ThreadID
}

// MutationInput is the canonical semantic payload accepted by retry-safe turn
// mutations. Items contains meaningful text, images, and canonical selections.
type MutationInput struct {
	Items []InputItem
}

// UnmarshalJSON decodes one input item. Skill and command selections accept
// exactly type and name, rejecting even empty extra fields. Text and image
// items keep ordinary JSON decode semantics.
func (i *InputItem) UnmarshalJSON(data []byte) error {
	type plain InputItem
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.Type == "skill" || decoded.Type == "command" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		for field := range fields {
			if field != "type" && field != "name" {
				return fmt.Errorf("%s input rejects field %q", decoded.Type, field)
			}
		}
	}
	*i = InputItem(decoded)
	return nil
}

// NormalizeMutationInput enforces the flag-day retry-safe mutation input
// shape. Text, image, and canonical skill/command selections are supported item
// types; blank text carries no semantic content and is removed. Selections
// carry only a canonical catalog name: populated body-ish or path-ish
// struct fields are rejected for Go callers the raw-key check cannot see, and
// the name is trimmed and required non-blank. Exact catalog identity and
// invocation policy remain consumption-time checks.
func NormalizeMutationInput(items []InputItem) (MutationInput, error) {
	normalized := MutationInput{Items: make([]InputItem, 0, len(items))}
	for i, item := range items {
		if item.VoicePresentation != nil {
			if len(items) != 1 || item.Type != "text" || strings.TrimSpace(item.Text) == "" || len(item.Mentions) != 0 {
				return MutationInput{}, errors.New("voice presentation requires one ordinary nonblank text item")
			}
			if err := ValidateVoicePresentation(item.VoicePresentation); err != nil {
				return MutationInput{}, err
			}
		}
		if item.Type != "text" && len(item.Mentions) > 0 {
			return MutationInput{}, fmt.Errorf("input[%d]: mentions belong only to text", i)
		}
		switch item.Type {
		case "text":
			if strings.TrimSpace(item.Text) == "" {
				continue
			}
		case "image":
			if err := validateMarkerMetadata(item.Metadata, false); err != nil {
				return MutationInput{}, fmt.Errorf("input[%d].metadata: %w", i, err)
			}
		case "file":
			if item.Text != "" || item.URL != "" || item.Path != "" || len(item.Mentions) != 0 || item.VoicePresentation != nil {
				return MutationInput{}, fmt.Errorf("input[%d].type %q rejects populated text, url, path, mentions, or voicePresentation fields", i, item.Type)
			}
			name := strings.TrimSpace(item.Name)
			if name == "" {
				return MutationInput{}, fmt.Errorf("input[%d].name is required for file items", i)
			}
			item.Name = name
			if len(item.Data) > MaxFileInputBytes {
				return MutationInput{}, fmt.Errorf("input[%d].data exceeds %d bytes", i, MaxFileInputBytes)
			}
			if err := validateMarkerMetadata(item.Metadata, true); err != nil {
				return MutationInput{}, fmt.Errorf("input[%d].metadata: %w", i, err)
			}
		case "skill", "command":
			if item.Text != "" || item.URL != "" || item.MediaType != "" || len(item.Data) != 0 || item.Path != "" || len(item.Metadata) != 0 {
				return MutationInput{}, fmt.Errorf("input[%d].type %q rejects populated text, url, mediaType, data, path, or metadata fields", i, item.Type)
			}
			name := strings.TrimSpace(item.Name)
			if name == "" {
				return MutationInput{}, fmt.Errorf("input[%d].name is required for %s selections", i, item.Type)
			}
			item.Name = name
		default:
			return MutationInput{}, fmt.Errorf("input[%d].type %q is unsupported; want text, image, file, skill, or command", i, item.Type)
		}
		normalized.Items = append(normalized.Items, cloneMutationInputItem(item))
	}
	for i, item := range normalized.Items {
		if len(item.Mentions) == 0 {
			continue
		}
		text := utf16.Encode([]rune(item.Text))
		end := 0
		for _, mention := range item.Mentions {
			selected := slices.ContainsFunc(normalized.Items, func(selection InputItem) bool {
				return (mention.Kind == "skill" || mention.Kind == "command") && selection.Type == mention.Kind && selection.Name == mention.Name
			})
			label := utf16.Encode([]rune("/" + mention.Name))
			if !selected || mention.Offset < end || mention.Offset > len(text) || len(label) > len(text)-mention.Offset || !slices.Equal(text[mention.Offset:mention.Offset+len(label)], label) {
				return MutationInput{}, fmt.Errorf("input[%d]: mentions must locate ordered, non-overlapping labels for canonical selections", i)
			}
			end = mention.Offset + len(label)
		}
	}
	return normalized, nil
}

// validateMarkerMetadata checks the optional inline-marker metadata carried
// by image and file items. A file item may also name its staged byte count
// and content hash, and rejects every other key; any other item type ignores
// them.
func validateMarkerMetadata(metadata map[string]string, fileItem bool) error {
	for key, value := range metadata {
		switch {
		case key == "marker":
			marker, err := strconv.Atoi(value)
			if err != nil || marker < 1 {
				return errors.New(`metadata "marker" must be a positive base-10 integer`)
			}
		case key == "size" && fileItem:
			if size, err := strconv.ParseInt(value, 10, 64); err != nil || size < 0 {
				return errors.New(`metadata "size" must be a non-negative base-10 integer`)
			}
		case key == "sha" && fileItem:
			if !isSHA256Hex(value) {
				return errors.New(`metadata "sha" must be a 64-character lowercase hex SHA-256`)
			}
		case fileItem:
			return fmt.Errorf("metadata key %q is not permitted", key)
		}
	}
	return nil
}

func isSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ValidateFileInputSupport is the pure consumption gate for file input
// items: any file item requires the target to advertise file input support.
func ValidateFileInputSupport(items []InputItem, supported bool) error {
	if supported {
		return nil
	}
	for i, item := range items {
		if item.Type == "file" {
			return fmt.Errorf("input[%d]: file input is unsupported on this target", i)
		}
	}
	return nil
}

// ValidateSkillInputSupport is the pure consumption gate for skill input
// items: any skill item requires the target to advertise skill input
// support. A false verdict means every skill item is an unsupported-input
// error, which is how an endpoint that has not wired skill consumption keeps
// rejecting skill selections.
func ValidateSkillInputSupport(items []InputItem, supported bool) error {
	if supported {
		return nil
	}
	for i, item := range items {
		if item.Type == "skill" {
			return fmt.Errorf("input[%d]: skill input is unsupported on this target", i)
		}
	}
	return nil
}

// ValidateCommandInputSupport rejects explicit command selections on targets
// without command consumption. Typed or pasted prose is unaffected.
func ValidateCommandInputSupport(items []InputItem, supported bool) error {
	if supported {
		return nil
	}
	for i, item := range items {
		if item.Type == "command" {
			return fmt.Errorf("input[%d]: command input is unsupported on this target", i)
		}
	}
	return nil
}

// HasContent reports whether normalization retained meaningful input.
func (i MutationInput) HasContent() bool {
	return len(i.Items) != 0
}

func cloneMutationInputItem(item InputItem) InputItem {
	item.Data = append([]byte(nil), item.Data...)
	item.Mentions = slices.Clone(item.Mentions)
	item.VoicePresentation = CloneVoicePresentation(item.VoicePresentation)
	if item.Metadata != nil {
		metadata := item.Metadata
		item.Metadata = make(map[string]string, len(metadata))
		maps.Copy(item.Metadata, metadata)
	}
	return item
}
