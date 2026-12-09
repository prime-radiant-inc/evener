package llm

import (
	"errors"
	"testing"
)

func TestNormalizeToolChoice(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		tc   ToolChoice
		mode string
		err  error
	}{
		{"empty mode is auto", ToolChoice{}, "auto", nil},
		{"auto mode is auto", ToolChoice{Mode: "auto"}, "auto", nil},
		{"mode is trimmed and case-folded", ToolChoice{Mode: "  AUTO  "}, "auto", nil},
		{"none mode is none", ToolChoice{Mode: "none"}, "none", nil},
		{"required mode is required", ToolChoice{Mode: "Required"}, "required", nil},
		{"named with a name is named", ToolChoice{Mode: "named", Name: "f"}, "named", nil},
		{"named with a blank name is a configuration error", ToolChoice{Mode: "named", Name: "  "}, "", &ConfigurationError{}},
		{"named with no name is a configuration error", ToolChoice{Mode: "named"}, "", &ConfigurationError{}},
		{"unrecognized mode is preserved for the provider's own error", ToolChoice{Mode: "Sometimes"}, "sometimes", nil},
		{"unrecognized mode keeps its trimmed spelling", ToolChoice{Mode: " sometimes "}, "sometimes", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mode, err := NormalizeToolChoice(tc.tc)
			if mode != tc.mode {
				t.Errorf("mode = %q, want %q", mode, tc.mode)
			}
			if tc.err == nil {
				if err != nil {
					t.Errorf("err = %v, want nil", err)
				}
				return
			}
			if _, ok := errors.AsType[*ConfigurationError](err); !ok {
				t.Errorf("err = %T, want *ConfigurationError", err)
			}
		})
	}
}
