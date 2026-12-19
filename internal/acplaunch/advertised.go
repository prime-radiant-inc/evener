// Package acplaunch holds what Evener derives from launching a harness,
// reading the ACP client and the profile together.
package acplaunch

import (
	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/internal/acpprofile"
)

// AdvertisedOptions projects a harness's advertised session config
// options onto the persisted profile shape. Only single-value selectors
// survive; nothing else has a New Session surface. Returns a non-nil empty
// slice when no selectors are advertised so callers distinguish an empty probe
// from a cache miss.
func AdvertisedOptions(options []acp.SessionConfigOption) []acpprofile.AdvertisedOption {
	out := []acpprofile.AdvertisedOption{}
	for _, o := range options {
		if o.Select == nil {
			continue
		}
		opt := acpprofile.AdvertisedOption{ID: string(o.Select.Id), Name: o.Select.Name, CurrentValue: string(o.Select.CurrentValue)}
		if o.Select.Category != nil {
			opt.Category = string(*o.Select.Category)
		}
		if o.Select.Options.Ungrouped != nil {
			for _, v := range *o.Select.Options.Ungrouped {
				opt.Values = append(opt.Values, acpprofile.AdvertisedValue{Value: string(v.Value), Name: v.Name})
			}
		}
		if o.Select.Options.Grouped != nil {
			for _, g := range *o.Select.Options.Grouped {
				header := g.Name
				if header == "" {
					header = string(g.Group)
				}
				for _, v := range g.Options {
					// A grouped value keeps its header in the label so two
					// same-named values stay distinguishable.
					name := header + " / " + v.Name
					opt.Values = append(opt.Values, acpprofile.AdvertisedValue{Value: string(v.Value), Name: name})
				}
			}
		}
		out = append(out, opt)
	}
	return out
}
