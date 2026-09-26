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
	return parsed, warnings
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

// fillModelType adds label-derived modalities and tool_call to a /v1/models
// entry only where the backend and models.dev left them missing. A null value
// counts as missing; any other value, including an empty list, is kept.
func fillModelType(entry map[string]any, route Route) {
	if missing(entry, "tool_call") && route.ToolCall != nil {
		entry["tool_call"] = *route.ToolCall
	}
	if len(route.InputModalities) == 0 && len(route.OutputModalities) == 0 {
		return
	}
	var modalities map[string]any
	if missing(entry, "modalities") {
		modalities = map[string]any{}
	} else if existing, ok := entry["modalities"].(map[string]any); ok {
		modalities = existing
	} else {
		return
	}
	if missing(modalities, "input") && len(route.InputModalities) > 0 {
		modalities["input"] = append([]string(nil), route.InputModalities...)
	}
	if missing(modalities, "output") && len(route.OutputModalities) > 0 {
		modalities["output"] = append([]string(nil), route.OutputModalities...)
	}
	if len(modalities) > 0 {
		entry["modalities"] = modalities
	}
}

func missing(entry map[string]any, key string) bool {
	value, ok := entry[key]
	return !ok || value == nil
}
