package acplaunch

import (
	"reflect"
	"testing"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/internal/acpprofile"
)

func TestAdvertisedOptionsKeepsSingleValueSelectors(t *testing.T) {
	values := make(acp.SessionConfigSelectOptionsUngrouped, 0, 2)
	values = append(values,
		acp.SessionConfigSelectOption{Value: "default", Name: "Default"},
		acp.SessionConfigSelectOption{Value: "opus", Name: "Opus"},
	)
	category := acp.SessionConfigOptionCategory("model")
	selects := acp.SessionConfigSelectOptions{Ungrouped: &values}
	options := []acp.SessionConfigOption{
		{Select: &acp.SessionConfigOptionSelect{
			Id: "model", Name: "Model", Category: &category,
			CurrentValue: "default", Options: selects,
		}},
		// Boolean options have no New Session surface yet.
		{Boolean: &acp.SessionConfigOptionBoolean{Id: "fast", Name: "Fast"}},
	}
	want := []acpprofile.AdvertisedOption{{
		ID: "model", Name: "Model", Category: "model", CurrentValue: "default",
		Values: []acpprofile.AdvertisedValue{{Value: "default", Name: "Default"}, {Value: "opus", Name: "Opus"}},
	}}
	if got := AdvertisedOptions(options); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected conversion: %+v", got)
	}
}

func TestAdvertisedOptionsOfNoneIsEmptyNotNil(t *testing.T) {
	got := AdvertisedOptions(nil)
	if got == nil || len(got) != 0 {
		t.Fatalf("AdvertisedOptions(nil) = %#v, want non-nil empty slice", got)
	}
}

func TestAdvertisedOptionsLabelsGroupedValuesWithTheirGroup(t *testing.T) {
	const fixtureGroup, fixtureName, fixtureValue = "fast-models", "Sonnet", "sonnet-4"
	grouped := acp.SessionConfigSelectOptionsGrouped{{
		Group:   fixtureGroup,
		Options: []acp.SessionConfigSelectOption{{Value: fixtureValue, Name: fixtureName}},
	}}
	options := []acp.SessionConfigOption{{Select: &acp.SessionConfigOptionSelect{
		Id: "model", Name: "Model", Options: acp.SessionConfigSelectOptions{Grouped: &grouped},
	}}}
	want := []acpprofile.AdvertisedValue{{Value: fixtureValue, Name: fixtureGroup + " / " + fixtureName}}
	if got := AdvertisedOptions(options); len(got) != 1 || !reflect.DeepEqual(got[0].Values, want) {
		t.Fatalf("unexpected grouped conversion: %+v", got)
	}
}
