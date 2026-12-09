package acpprofile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// AdvertisedOption is one single-value selector a harness advertised for new
// sessions, in the vendor's own terms. Options the harness does not offer are
// simply absent: a profile without entries renders no selectors.
type AdvertisedOption struct {
	ID, Name, Category, CurrentValue string
	Values                           []AdvertisedValue
}

// AdvertisedValue is one selectable value of an AdvertisedOption.
type AdvertisedValue struct {
	Value, Name string
}

// advertisedOptionsFile pins persisted options to the installation that
// advertised them; a fingerprint change invalidates the cache.
type advertisedOptionsFile struct {
	Fingerprint string             `json:"fingerprint"`
	Options     []AdvertisedOption `json:"options"`
}

const advertisedOptionsDir = "harness-options"

// FromSessionConfigOptions projects a harness's advertised session config
// options onto the persisted profile shape. Only single-value selectors
// survive; nothing else has a New Session surface. Returns a non-nil empty
// slice when no selectors are advertised so callers distinguish an empty probe
// from a cache miss.
func FromSessionConfigOptions(options []acp.SessionConfigOption) []AdvertisedOption {
	out := []AdvertisedOption{}
	for _, o := range options {
		if o.Select == nil {
			continue
		}
		opt := AdvertisedOption{ID: string(o.Select.Id), Name: o.Select.Name, CurrentValue: string(o.Select.CurrentValue)}
		if o.Select.Category != nil {
			opt.Category = string(*o.Select.Category)
		}
		if o.Select.Options.Ungrouped != nil {
			for _, v := range *o.Select.Options.Ungrouped {
				opt.Values = append(opt.Values, AdvertisedValue{Value: string(v.Value), Name: v.Name})
			}
		}
		if o.Select.Options.Grouped != nil {
			for _, g := range *o.Select.Options.Grouped {
				for _, v := range g.Options {
					// A grouped value keeps its header in the label so two
					// same-named values stay distinguishable.
					name := string(g.Group) + " / " + v.Name
					opt.Values = append(opt.Values, AdvertisedValue{Value: string(v.Value), Name: name})
				}
			}
		}
		out = append(out, opt)
	}
	return out
}

// SaveAdvertisedOptions persists the options a harness advertised in a cache
// directory outside the managed harness installation directories (creating
// harnesses/<id> would make Settings treat a PATH installation as a broken
// managed install). Callers that treat options as optional may ignore the
// error; a launch never depends on this cache.
func SaveAdvertisedOptions(root, id, fingerprint string, options []AdvertisedOption) error {
	if !filepath.IsAbs(root) {
		return errors.New("ACP profile registry requires an absolute host state directory")
	}
	dir := filepath.Join(root, advertisedOptionsDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if options == nil {
		options = []AdvertisedOption{}
	}
	data, err := json.Marshal(advertisedOptionsFile{Fingerprint: fingerprint, Options: options})
	if err != nil {
		return err
	}
	return fsatomic.Write(filepath.Join(dir, id+".json"), data, 0600)
}

// AdvertisedOptionsFor returns the options persisted for the given
// installation fingerprint, or nil when none are recorded, the installation
// changed, or the file cannot be read. A successful probe that advertised zero
// options returns a non-nil empty slice so callers do not re-probe on every
// visit.
func AdvertisedOptionsFor(root, id, fingerprint string) []AdvertisedOption {
	if !filepath.IsAbs(root) || fingerprint == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(root, advertisedOptionsDir, id+".json"))
	if err != nil {
		return nil
	}
	var file advertisedOptionsFile
	if json.Unmarshal(data, &file) != nil || file.Fingerprint != fingerprint || file.Options == nil {
		return nil
	}
	return file.Options
}
