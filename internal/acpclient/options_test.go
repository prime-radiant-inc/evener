package acpclient

import (
	"reflect"
	"testing"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/internal/acpprofile"
)

func selectOption(id, name, category, current string, values [][2]string) acp.SessionConfigOption {
	out := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(values))
	for _, v := range values {
		out = append(out, acp.SessionConfigSelectOption{Value: acp.SessionConfigValueId(v[0]), Name: v[1]})
	}
	cat := acp.SessionConfigOptionCategory(category)
	return acp.SessionConfigOption{Select: &acp.SessionConfigOptionSelect{
		Id: acp.SessionConfigId(id), Name: name, Category: &cat,
		CurrentValue: acp.SessionConfigValueId(current), Options: acp.SessionConfigSelectOptions{Ungrouped: &out},
	}}
}

func TestAdvertisedOptionsConversion(t *testing.T) {
	options := AdvertisedOptions([]acp.SessionConfigOption{
		selectOption("model", "Model", "model", "default", [][2]string{{"default", "Default"}, {"opus", "Opus"}}),
		{Boolean: &acp.SessionConfigOptionBoolean{Id: "fast", Name: "Fast"}},
	})
	want := []acpprofile.AdvertisedOption{{
		ID: "model", Name: "Model", Category: "model", CurrentValue: "default",
		Values: []acpprofile.AdvertisedValue{{Value: "default", Name: "Default"}, {Value: "opus", Name: "Opus"}},
	}}
	if len(options) != 1 || !reflect.DeepEqual(options[0], want[0]) {
		t.Fatalf("unexpected conversion: %+v", options)
	}
}
