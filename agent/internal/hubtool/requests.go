package hubtool

import (
	"bytes"
	"encoding/json"

	"primeradiant.com/evener/appwire"
)

// OperationResult keeps the hub's error instead of returning a zero-value
// response envelope beside it.
func OperationResult(response appwire.SessionOperationResponse, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return response, nil
}

// DecodeInput builds a start, queue or steer request with the observed ask fence.
func DecodeInput(args map[string]any) (appwire.SessionOperationRequest, error) {
	var request appwire.SessionOperationRequest
	for key := range args {
		switch key {
		case "to", "input_mode", "content", "input", "client_mutation_id", "expected_instance_id", "expected_ask_revision", "expected_ask_boot_generation", "intent":
		default:
			return request, appwire.InvalidParams("ordinary delegate arguments cannot be combined with Manager input")
		}
	}
	to, _ := args["to"].(string)
	if _, err := appwire.ParseRef(to); err != nil {
		return request, appwire.InvalidParams(err.Error())
	}
	_, hasText := args["content"]
	_, hasInput := args["input"]
	if hasText == hasInput {
		return request, appwire.InvalidParams("provide exactly one of content or typed input")
	}
	var fence struct {
		Revision       *uint64 `json:"expected_ask_revision"`
		BootGeneration string  `json:"expected_ask_boot_generation"`
	}
	raw, err := json.Marshal(map[string]any{"expected_ask_revision": args["expected_ask_revision"], "expected_ask_boot_generation": args["expected_ask_boot_generation"]})
	if err != nil {
		return request, appwire.InvalidParams(err.Error())
	}
	if err := json.Unmarshal(raw, &fence); err != nil {
		return request, appwire.InvalidParams(err.Error())
	}
	if err := validateManagerAskFence(args, fence.Revision, fence.BootGeneration); err != nil {
		return request, err
	}
	var input []appwire.InputItem
	if hasText {
		text, ok := args["content"].(string)
		if !ok {
			return request, appwire.InvalidParams("content must be text")
		}
		input = []appwire.InputItem{{Type: "text", Text: text}}
	} else {
		raw, err := json.Marshal(args["input"])
		if err != nil {
			return request, err
		}
		decoded, err := DecodeArguments[[]appwire.InputItem](raw)
		if err != nil {
			return request, err
		}
		input = *decoded
	}
	id, _ := args["client_mutation_id"].(string)
	instance, _ := args["expected_instance_id"].(string)
	switch args["input_mode"] {
	case "start":
		request.Start = &appwire.TurnStartParams{Ref: to, Input: input, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedAskRevision: fence.Revision, ExpectedAskBootGeneration: fence.BootGeneration}
	case "queue":
		request.Queue = &appwire.TurnQueueParams{Ref: to, Input: input, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedAskRevision: fence.Revision, ExpectedAskBootGeneration: fence.BootGeneration}
	case "steer":
		request.Steer = &appwire.TurnSteerParams{Ref: to, Input: input, ClientMutationID: id, ExpectedInstanceID: instance, ExpectedAskRevision: fence.Revision, ExpectedAskBootGeneration: fence.BootGeneration}
	default:
		return request, appwire.InvalidParams("input_mode must be start, queue or steer")
	}
	return request, nil
}

func validateManagerAskFence(fields map[string]any, revision *uint64, bootGeneration string) error {
	_, hasRevision := fields["expected_ask_revision"]
	_, hasBootGeneration := fields["expected_ask_boot_generation"]
	if hasRevision != hasBootGeneration || (hasRevision && revision == nil) {
		return appwire.InvalidParams("provide both observed ask identity fields")
	}
	return appwire.ValidateAskFence(revision, bootGeneration)
}

// DecodeRead selects the requested read operation and validates it with appwire.
func DecodeRead(name string, args map[string]any) (appwire.SessionOperationRequest, error) {
	var request appwire.SessionOperationRequest
	for key := range args {
		if key != "hub" && key != "intent" {
			return request, appwire.InvalidParams("hub arguments cannot be combined with ordinary arguments")
		}
	}
	raw, err := json.Marshal(args["hub"])
	if err != nil {
		return request, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	switch name {
	case "job_list":
		var mode struct {
			Mode string `json:"mode"`
		}
		if err := json.Unmarshal(raw, &mode); err != nil {
			return request, appwire.InvalidParams(err.Error())
		}
		switch mode.Mode {
		case "discovery":
			var p struct {
				Mode string `json:"mode"`
				appwire.ThreadListParams
			}
			if err := decoder.Decode(&p); err != nil {
				return request, appwire.InvalidParams(err.Error())
			}
			request.Discover = &p.ThreadListParams
		case "tasks":
			var page struct {
				Mode string `json:"mode"`
				appwire.SessionTasksRequest
			}
			if err := decoder.Decode(&page); err != nil {
				return request, appwire.InvalidParams(err.Error())
			}
			if _, err := appwire.ParseRef(page.Ref); err != nil {
				return request, appwire.InvalidParams(err.Error())
			}
			request.Tasks = &page.SessionTasksRequest
		case "activity":
			var page struct {
				Mode string `json:"mode"`
				appwire.SessionActivityRequest
			}
			if err := decoder.Decode(&page); err != nil {
				return request, appwire.InvalidParams(err.Error())
			}
			if _, err := appwire.ParseRef(page.Ref); err != nil {
				return request, appwire.InvalidParams(err.Error())
			}
			request.Activity = &page.SessionActivityRequest
		default:
			return request, appwire.InvalidParams("unknown Manager list mode")
		}
	case "model_list":
		var p struct {
			Host    string `json:"host"`
			CWD     string `json:"cwd"`
			Refresh bool   `json:"refresh"`
		}
		if err := decoder.Decode(&p); err != nil {
			return request, appwire.InvalidParams(err.Error())
		}
		if p.Host == "" {
			return request, appwire.InvalidParams("selected host is required")
		}
		request.Models = &appwire.ModelListParams{Harness: p.Host, CWD: p.CWD, Refresh: p.Refresh}
	case "read_transcript":
		var p struct {
			appwire.SessionFetchRequest
			JobID       string `json:"jobId"`
			Cursor      string `json:"cursor"`
			ItemLimit   int    `json:"itemLimit"`
			MaxBytes    int64  `json:"maxBytes"`
			BeforeBytes *int64 `json:"beforeBytes"`
			appwire.ThreadWindowParams
		}
		if err := decoder.Decode(&p); err != nil {
			return request, appwire.InvalidParams(err.Error())
		}
		if _, err := appwire.ParseRef(p.Ref); err != nil {
			return request, appwire.InvalidParams(err.Error())
		}
		if p.FetchCursor != "" {
			if p.JobID != "" || p.Cursor != "" || p.ItemLimit != 0 || p.MaxBytes != 0 || p.BeforeBytes != nil || p.TurnWindow != nil || len(p.ItemTypes) != 0 || p.PreviewBytes != 0 || p.MessageBytes != 0 || p.WindowBudgetBytes != 0 {
				return request, appwire.InvalidParams("fetch cannot combine transcript read bounds")
			}
			request.Fetch = &appwire.SessionFetchRequest{Ref: p.Ref, FetchCursor: p.FetchCursor}
		} else if p.JobID != "" {
			if p.Cursor != "" || p.ItemLimit != 0 || p.TurnWindow != nil || len(p.ItemTypes) != 0 || p.PreviewBytes != 0 || p.MessageBytes != 0 || p.WindowBudgetBytes != 0 {
				return request, appwire.InvalidParams("job output cannot combine history cursors")
			}
			request.JobOutput = &appwire.JobsOutputParams{Ref: p.Ref, JobID: p.JobID, MaxBytes: p.MaxBytes, BeforeBytes: p.BeforeBytes}
		} else {
			if p.MaxBytes != 0 || p.BeforeBytes != nil {
				return request, appwire.InvalidParams("history cannot combine job output bounds")
			}
			request.Turns = &appwire.ThreadTurnsListParams{
				Ref: p.Ref, Cursor: p.Cursor, ItemLimit: p.ItemLimit,
				ThreadWindowParams: p.ThreadWindowParams,
			}
		}
	default:
		var p struct {
			Ref                       string  `json:"ref"`
			JobID                     string  `json:"jobId"`
			ExpectedAskRevision       *uint64 `json:"expected_ask_revision"`
			ExpectedAskBootGeneration string  `json:"expected_ask_boot_generation"`
			Offset                    *int    `json:"offset"`
			Limit                     *int    `json:"limit"`
		}
		if err := decoder.Decode(&p); err != nil {
			return request, appwire.InvalidParams(err.Error())
		}
		if _, err := appwire.ParseRef(p.Ref); err != nil {
			return request, appwire.InvalidParams(err.Error())
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			return request, appwire.InvalidParams(err.Error())
		}
		page := false
		for _, key := range []string{"expected_ask_revision", "expected_ask_boot_generation", "offset", "limit"} {
			if value, present := fields[key]; present {
				page = true
				if value == nil {
					return request, appwire.InvalidParams("pending ask page fields cannot be null")
				}
			}
		}
		if page {
			if _, present := fields["jobId"]; present {
				return request, appwire.InvalidParams("pending ask pages cannot combine job arguments")
			}
			if p.ExpectedAskRevision == nil {
				return request, appwire.InvalidParams("pending ask pages require the observed ask pair")
			}
			if err := validateManagerAskFence(fields, p.ExpectedAskRevision, p.ExpectedAskBootGeneration); err != nil {
				return request, err
			}
			request.Read = &appwire.ThreadReadParams{Ref: p.Ref, ExpectedAskRevision: p.ExpectedAskRevision, ExpectedAskBootGeneration: p.ExpectedAskBootGeneration, Offset: p.Offset, Limit: p.Limit}
		} else if p.JobID != "" {
			request.Job = &appwire.JobsGetParams{Ref: p.Ref, JobID: p.JobID}
		} else {
			request.Read = &appwire.ThreadReadParams{Ref: p.Ref}
		}
	}
	return request, request.Validate()
}
