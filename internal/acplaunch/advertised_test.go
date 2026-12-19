package acplaunch

import (
	"reflect"
	"strings"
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

// A grouped value's label carries the group's human-readable name, or its id
// when the harness names no group, beside the value's own name.
func TestAdvertisedOptionsLabelsGroupedValuesWithTheirGroup(t *testing.T) {
	const groupID, valueName, value = "group-id-7f2c", "value-name-41ad", "sonnet-4"
	for _, tc := range []struct {
		name, groupName, labelHas, labelLacks string
	}{
		{"named group", "group-name-c93e", "group-name-c93e", groupID},
		{"unnamed group", "", groupID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grouped := acp.SessionConfigSelectOptionsGrouped{{
				Group:   groupID,
				Name:    tc.groupName,
				Options: []acp.SessionConfigSelectOption{{Value: value, Name: valueName}},
			}}
			options := []acp.SessionConfigOption{{Select: &acp.SessionConfigOptionSelect{
				Id: "model", Name: "Model", Options: acp.SessionConfigSelectOptions{Grouped: &grouped},
			}}}
			got := AdvertisedOptions(options)
			if len(got) != 1 || len(got[0].Values) != 1 || got[0].Values[0].Value != value {
				t.Fatalf("unexpected grouped conversion: %+v", got)
			}
			label := got[0].Values[0].Name
			if !strings.Contains(label, tc.labelHas) || !strings.Contains(label, valueName) {
				t.Fatalf("label %q lacks %q or %q", label, tc.labelHas, valueName)
			}
			if tc.labelLacks != "" && strings.Contains(label, tc.labelLacks) {
				t.Fatalf("label %q carries %q", label, tc.labelLacks)
			}
		})
	}
}
