package hubtool

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/appwire"
)

// ListPrevalidator refuses a job_list hub call by naming the
// argument that is wrong and showing a call the advertised schema accepts.
// The generic schema explanation collapses the hub anyOf onto "hub" as a
// whole, with an empty example, so a caller learns neither what to fix nor
// what a valid call looks like. Arms and their declared arguments come from
// the composed definition, so a new hub argument or mode reaches both the
// refusal and its example without a second hand-maintained list.
func ListPrevalidator(params map[string]any, previous func(map[string]any) error) func(map[string]any) error {
	hubSchema, _ := params["properties"].(map[string]any)["hub"].(map[string]any)
	arms := hubListArms(hubSchema)
	if len(arms) == 0 {
		return previous
	}
	modes := make([]string, 0, len(arms))
	for _, arm := range arms {
		modes = append(modes, arm.mode)
	}
	allowed := strings.Join(modes, ", ")
	return func(args map[string]any) error {
		if previous != nil {
			if err := previous(args); err != nil {
				return err
			}
		}
		raw, present := args["hub"]
		if !present || raw == nil {
			return nil
		}
		hub, ok := raw.(map[string]any)
		if !ok {
			return nil
		}
		mode, _ := hub["mode"].(string)
		arm, found := hubListArmForMode(arms, mode)
		if !found {
			if mode == "" {
				return hubListRefusal(arms[0], hub, "hub is missing required argument hub.mode; set hub.mode to one of %s", allowed)
			}
			return hubListRefusal(arms[0], hub, "hub.mode %q is not one of %s", mode, allowed)
		}
		var extras []string
		for field, value := range hub {
			if field == "mode" || value == nil {
				continue
			}
			declared, ok := arm.props[field]
			if !ok {
				extras = append(extras, field)
				continue
			}
			if problem := hubValueProblem(declared, value); problem != "" {
				return hubListRefusal(arm, hub, "hub.%s %s", field, problem)
			}
		}
		if len(extras) > 0 {
			slices.Sort(extras)
			accepted := slices.Sorted(maps.Keys(arm.props))
			return hubListRefusal(arm, hub, "hub does not accept %s for mode %s; hub.%s accepts %s",
				strings.Join(extras, ", "), mode, mode, strings.Join(accepted, ", "))
		}
		for _, field := range arm.required {
			if field == "mode" {
				continue
			}
			if value, ok := hub[field]; ok && value != nil {
				continue
			}
			return hubListRefusal(arm, hub, "hub is missing required argument hub.%s for mode %s", field, mode)
		}
		return nil
	}
}

type hubListProp struct {
	typ   string
	items string
	enum  []string
}

type hubListArm struct {
	mode     string
	required []string
	props    map[string]hubListProp
	schema   map[string]any
}

func hubListArms(hubSchema map[string]any) []hubListArm {
	rawArms, _ := hubSchema["anyOf"].([]any)
	arms := make([]hubListArm, 0, len(rawArms))
	for _, raw := range rawArms {
		armSchema, _ := raw.(map[string]any)
		props, _ := armSchema["properties"].(map[string]any)
		arm := hubListArm{required: hubListStrings(armSchema["required"]), props: make(map[string]hubListProp, len(props)), schema: armSchema}
		for field, rawProp := range props {
			propSchema, _ := rawProp.(map[string]any)
			prop := hubListProp{enum: hubListStrings(propSchema["enum"])}
			prop.typ, _ = propSchema["type"].(string)
			if items, ok := propSchema["items"].(map[string]any); ok {
				prop.items, _ = items["type"].(string)
			}
			arm.props[field] = prop
			if field == "mode" && len(prop.enum) > 0 {
				arm.mode = prop.enum[0]
			}
		}
		arms = append(arms, arm)
	}
	return arms
}

func hubListArmForMode(arms []hubListArm, mode string) (hubListArm, bool) {
	for _, arm := range arms {
		if arm.mode == mode {
			return arm, true
		}
	}
	return hubListArm{}, false
}

func hubListStrings(value any) []string {
	switch typed := value.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

func hubListValueMatchesType(value any, want string) bool {
	switch want {
	case "string":
		_, ok := value.(string)
		return ok
	case "integer":
		number, ok := value.(float64)
		return ok && number == float64(int64(number))
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	}
	return true
}

// hubListExample renders the smallest call the arm's own schema accepts, with
// the repair package's renderer supplying every field the caller omitted or
// got wrong. A value the caller supplied and the arm accepts — a listed enum
// member, the right JSON type, a qualified ref — survives into the example,
// so resending it asks for what the caller meant rather than a default.
func hubListExample(arm hubListArm, hub map[string]any) string {
	rendered := repair.MinimalExample(arm.schema)
	var example map[string]any
	if err := json.Unmarshal([]byte(rendered), &example); err != nil {
		return `{"hub":` + rendered + `}`
	}
	for field, value := range hub {
		if field == "mode" || value == nil {
			continue
		}
		declared, ok := arm.props[field]
		if !ok {
			continue
		}
		if field == "ref" {
			example[field] = usableHubRef(value)
			continue
		}
		if hubValueProblem(declared, value) != "" {
			continue
		}
		example[field] = value
	}
	// A schema placeholder for a ref passes validation but fails ref parsing
	// before dispatch, so an arm that needs one always shows a resolvable ref.
	if _, needsRef := arm.props["ref"]; needsRef {
		if text, _ := example["ref"].(string); !usableHubRefIsRef(text) {
			example["ref"] = usableHubRef(hub["ref"])
		}
	}
	data, err := json.Marshal(map[string]any{"hub": example})
	if err != nil {
		return `{"hub":` + rendered + `}`
	}
	return string(data)
}

// hubValueProblem reports why value is not an accepted value for a declared
// hub property, or "" when the arm accepts it. The refusal naming and the
// example carry-over both ask this one predicate, so the example can only
// keep values the arm accepts.
func hubValueProblem(declared hubListProp, value any) string {
	if !hubListValueMatchesType(value, declared.typ) {
		if declared.typ == "array" && declared.items != "" {
			return "must be an array of " + declared.items + "s"
		}
		return "must be a " + declared.typ
	}
	if items, isArray := value.([]any); isArray && declared.items != "" {
		for _, item := range items {
			if !hubListValueMatchesType(item, declared.items) {
				return "must be an array of " + declared.items + "s"
			}
		}
	}
	// Every integer hub argument is a count or an offset; a negative one
	// would read as "unset" to the page cut and silently return the whole
	// roster.
	if number, isNumber := value.(float64); isNumber && declared.typ == "integer" && number < 0 {
		return "must be zero or greater"
	}
	if text, isText := value.(string); isText && len(declared.enum) > 0 && !slices.Contains(declared.enum, text) {
		return fmt.Sprintf("%q is not one of %s", text, strings.Join(declared.enum, ", "))
	}
	return ""
}

// hubListRefusal names the offending hub argument and shows an accepted call.
// A ref-taking arm the caller left without a usable ref says where one comes
// from, since no self-made ref names a real session.
func hubListRefusal(arm hubListArm, hub map[string]any, format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	if _, needsRef := arm.props["ref"]; needsRef {
		supplied, _ := hub["ref"].(string)
		if !usableHubRefIsRef(supplied) {
			message += "; ref must be a qualified session ref returned by hub discovery"
		}
	}
	return fmt.Errorf("job_list: %s\nExample: %s", message, hubListExample(arm, hub))
}

func usableHubRefIsRef(text string) bool {
	_, err := appwire.ParseRef(text)
	return err == nil
}

// usableHubRef returns value when it is a qualified source:thread ref, else a
// placeholder every source can resolve.
func usableHubRef(value any) string {
	text, _ := value.(string)
	if _, err := appwire.ParseRef(text); err != nil {
		return "local:session"
	}
	return text
}
