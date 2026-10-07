package router

import (
	"fmt"
	"strings"
)

// modalityTokens is the modality vocabulary shared with njia and its clients.
var modalityTokens = map[string]struct{}{
	"text": {}, "image": {}, "audio": {}, "video": {}, "pdf": {}, "embedding": {},
}

type modelType struct {
	InputModalities  []string
	OutputModalities []string
	ToolCall         *bool
	ReasoningEffort  []string
}

// parseModelType reads the optional model-type labels. They only describe
// metadata, so an invalid value is reported and ignored instead of making the
// container unroutable.
func parseModelType(labels map[string]string) (modelType, []string) {
	var parsed modelType
	var warnings []string
	var err error
	if parsed.InputModalities, err = parseModalities(labels[LabelInputModalities]); err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid %s ignored: %v", LabelInputModalities, err))
	}
	if parsed.OutputModalities, err = parseModalities(labels[LabelOutputModalities]); err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid %s ignored: %v", LabelOutputModalities, err))
	}
	if parsed.ToolCall, err = parseToolCall(labels[LabelToolCall]); err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid %s ignored: %v", LabelToolCall, err))
	}
	if parsed.ReasoningEffort, err = parseReasoningEffort(labels[LabelReasoningEffort]); err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid %s ignored: %v", LabelReasoningEffort, err))
	}
	return parsed, warnings
}

// Disabled reasoning is advertised as none; off is a label spelling alias.
func parseReasoningEffort(value string) ([]string, error) {
	efforts := parseCommaSeparated(value, func(token string) string {
		token = strings.ToLower(token)
		if token == "off" {
			return "none"
		}
		return token
	})
	for _, effort := range efforts {
		switch effort {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max", "default":
		default:
			return nil, fmt.Errorf("%q is not one of none (or off), minimal, low, medium, high, xhigh, max, default", effort)
		}
	}
	if len(efforts) == 0 {
		return nil, nil
	}
	return efforts, nil
}

func parseModalities(value string) ([]string, error) {
	modalities := parseCommaSeparated(value, strings.ToLower)
	for _, modality := range modalities {
		if _, ok := modalityTokens[modality]; !ok {
			return nil, fmt.Errorf("%q is not one of text, image, audio, video, pdf, embedding", modality)
		}
	}
	if len(modalities) == 0 {
		return nil, nil
	}
	return modalities, nil
}

func parseToolCall(value string) (*bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return nil, nil
	case "true":
		toolCall := true
		return &toolCall, nil
	case "false":
		toolCall := false
		return &toolCall, nil
	default:
		return nil, fmt.Errorf("%q is not true or false", value)
	}
}

// applyModelType writes label-derived capabilities over a
// /v1/models entry. Labels are only set where the backend and models.dev are
// missing or wrong, so a defined label replaces the source value for its own
// field; an unset label leaves the source value, including null, untouched.
func applyModelType(entry map[string]any, route Route) {
	if len(route.ReasoningEffort) > 0 {
		enabled := false
		for _, effort := range route.ReasoningEffort {
			if effort != "none" {
				enabled = true
			}
		}
		entry["reasoning"] = enabled
		if enabled {
			entry["reasoning_options"] = []map[string]any{{
				"type": "effort", "values": append([]string(nil), route.ReasoningEffort...),
			}}
		} else {
			delete(entry, "reasoning_options")
		}
	}
	if route.ToolCall != nil {
		entry["tool_call"] = *route.ToolCall
	}
	if len(route.InputModalities) == 0 && len(route.OutputModalities) == 0 {
		return
	}
	modalities, ok := entry["modalities"].(map[string]any)
	if !ok {
		modalities = map[string]any{}
	}
	if len(route.InputModalities) > 0 {
		modalities["input"] = append([]string(nil), route.InputModalities...)
	}
	if len(route.OutputModalities) > 0 {
		modalities["output"] = append([]string(nil), route.OutputModalities...)
	}
	entry["modalities"] = modalities
}
