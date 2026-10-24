package router

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	LabelEnabled     = "tambo.enabled"
	LabelModel       = "tambo.model"
	LabelAliases     = "tambo.aliases"
	LabelPort        = "tambo.port"
	LabelDropHeaders = "tambo.drop_headers"
	LabelDropJSON    = "tambo.drop_json_paths"
	LabelMapJSON     = "tambo.map_json_values"
	LabelSetJSON     = "tambo.set_json_values"
	// Defined model-type labels override /v1/models metadata from the
	// backend and models.dev; see model_type.go.
	LabelInputModalities  = "tambo.input_modalities"
	LabelOutputModalities = "tambo.output_modalities"
	LabelToolCall         = "tambo.tool_call"
	LabelReasoningEffort  = "tambo.reasoning_effort"
	modelAliasPrefix      = "tambo/"
)

type Container struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
	State  string            `json:"state,omitempty"`
}

type Route struct {
	Model       string         `json:"model"`
	TargetModel string         `json:"target_model,omitempty"`
	Container   string         `json:"container"`
	URL         *url.URL       `json:"-"`
	URLString   string         `json:"url"`
	Healthy     bool           `json:"healthy"`
	Conflict    bool           `json:"conflict"`
	DropHeaders []string       `json:"drop_headers,omitempty"`
	DropJSON    []string       `json:"drop_json_paths,omitempty"`
	MapJSON     []JSONValueMap `json:"map_json_values,omitempty"`
	SetJSON     []JSONValueSet `json:"set_json_values,omitempty"`

	InputModalities  []string `json:"input_modalities,omitempty"`
	OutputModalities []string `json:"output_modalities,omitempty"`
	ToolCall         *bool    `json:"tool_call,omitempty"`
	ReasoningEffort  []string `json:"reasoning_effort,omitempty"`
}

type Conflict struct {
	Model  string  `json:"model"`
	Routes []Route `json:"routes"`
}

type Warning struct {
	Container string `json:"container,omitempty"`
	Message   string `json:"message"`
}

type Snapshot struct {
	GeneratedAt time.Time           `json:"generated_at"`
	Routes      map[string]Route    `json:"routes"`
	Conflicts   map[string]Conflict `json:"conflicts"`
	Warnings    []Warning           `json:"warnings,omitempty"`
}

type Store struct {
	value atomic.Value // Snapshot
}

func NewStore() *Store {
	s := &Store{}
	s.Store(EmptySnapshot())
	return s
}

func EmptySnapshot() Snapshot {
	return Snapshot{GeneratedAt: time.Now().UTC(), Routes: map[string]Route{}, Conflicts: map[string]Conflict{}}
}

func (s *Store) Store(snapshot Snapshot) {
	if snapshot.Routes == nil {
		snapshot.Routes = map[string]Route{}
	}
	if snapshot.Conflicts == nil {
		snapshot.Conflicts = map[string]Conflict{}
	}
	s.value.Store(snapshot)
}

func (s *Store) Snapshot() Snapshot {
	if snapshot, ok := s.value.Load().(Snapshot); ok {
		return snapshot
	}
	return EmptySnapshot()
}

func (s *Store) Lookup(model string) (Route, bool) {
	snapshot := s.Snapshot()
	if conflict, ok := snapshot.Conflicts[model]; ok {
		return Route{Model: model, Conflict: true, Healthy: false, Container: conflictContainerSummary(conflict.Routes)}, true
	}
	route, ok := snapshot.Routes[model]
	return route, ok
}

func (s *Store) Models() []Route {
	snapshot := s.Snapshot()
	models := make([]Route, 0, len(snapshot.Routes))
	for _, route := range snapshot.Routes {
		models = append(models, route)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Model < models[j].Model })
	return models
}

func BuildSnapshot(containers []Container) Snapshot {
	candidates := map[string][]Route{}
	warnings := []Warning{}

	for _, c := range containers {
		labels := c.Labels
		if labels == nil || labels[LabelEnabled] != "true" {
			continue
		}

		name := normalizeContainerName(c.Name)
		model := strings.TrimSpace(labels[LabelModel])
		if model == "" {
			warnings = append(warnings, Warning{Container: name, Message: "enabled container ignored: missing or empty tambo.model"})
			continue
		}

		portValue := strings.TrimSpace(labels[LabelPort])
		port, err := strconv.Atoi(portValue)
		if err != nil || port < 1 || port > 65535 {
			warnings = append(warnings, Warning{Container: name, Message: fmt.Sprintf("enabled container ignored: invalid tambo.port %q", portValue)})
			continue
		}

		upstream, err := url.Parse(fmt.Sprintf("http://%s:%d", name, port))
		if err != nil || upstream.Host == "" {
			warnings = append(warnings, Warning{Container: name, Message: fmt.Sprintf("enabled container ignored: invalid upstream address: %v", err)})
			continue
		}
		dropHeaders, err := parseDropHeaders(labels[LabelDropHeaders])
		if err != nil {
			warnings = append(warnings, Warning{Container: name, Message: fmt.Sprintf("enabled container ignored: invalid %s: %v", LabelDropHeaders, err)})
			continue
		}
		dropJSON, err := parseDropJSONPaths(labels[LabelDropJSON])
		if err != nil {
			warnings = append(warnings, Warning{Container: name, Message: fmt.Sprintf("enabled container ignored: invalid %s: %v", LabelDropJSON, err)})
			continue
		}
		mapJSON, err := parseMapJSONValues(labels[LabelMapJSON])
		if err != nil {
			warnings = append(warnings, Warning{Container: name, Message: fmt.Sprintf("enabled container ignored: invalid %s: %v", LabelMapJSON, err)})
			continue
		}
		setJSON, err := parseSetJSONValues(labels[LabelSetJSON])
		if err != nil {
			warnings = append(warnings, Warning{Container: name, Message: fmt.Sprintf("enabled container ignored: invalid %s: %v", LabelSetJSON, err)})
			continue
		}
		modelType, typeWarnings := parseModelType(labels)
		for _, message := range typeWarnings {
			warnings = append(warnings, Warning{Container: name, Message: message})
		}
		models := []string{model}
		seenAliases := map[string]struct{}{model: {}}
		for _, alias := range parseAliases(labels[LabelAliases]) {
			if _, ok := seenAliases[alias]; ok {
				continue
			}
			seenAliases[alias] = struct{}{}
			models = append(models, alias, modelAliasPrefix+alias)
		}
		seen := make(map[string]struct{}, len(models))
		for _, routeModel := range models {
			if _, ok := seen[routeModel]; ok {
				continue
			}
			seen[routeModel] = struct{}{}
			route := Route{
				Model: routeModel, TargetModel: model, Container: name,
				URL: upstream, URLString: upstream.String(), Healthy: true,
				DropHeaders: dropHeaders, DropJSON: dropJSON, MapJSON: mapJSON, SetJSON: setJSON,
				InputModalities: modelType.InputModalities, OutputModalities: modelType.OutputModalities,
				ToolCall: modelType.ToolCall, ReasoningEffort: modelType.ReasoningEffort,
			}
			candidates[routeModel] = append(candidates[routeModel], route)
		}
	}

	routes := map[string]Route{}
	conflicts := map[string]Conflict{}
	for model, found := range candidates {
		if len(found) == 1 {
			routes[model] = found[0]
			continue
		}
		for i := range found {
			found[i].Conflict = true
			found[i].Healthy = false
		}
		conflicts[model] = Conflict{Model: model, Routes: found}
		warnings = append(warnings, Warning{Message: fmt.Sprintf("duplicate model or alias registration for %q across %d containers", model, len(found))})
	}

	return Snapshot{GeneratedAt: time.Now().UTC(), Routes: routes, Conflicts: conflicts, Warnings: warnings}
}

func parseAliases(value string) []string {
	return parseCommaSeparated(value, func(value string) string { return value })
}

func parseDropHeaders(value string) ([]string, error) {
	headers := parseCommaSeparated(value, http.CanonicalHeaderKey)
	for _, header := range headers {
		if !validHeaderName(header) {
			return nil, fmt.Errorf("%q is not a valid HTTP header name", header)
		}
	}
	return headers, nil
}

func parseDropJSONPaths(value string) ([]string, error) {
	paths := parseCommaSeparated(value, func(value string) string { return value })
	for _, path := range paths {
		if _, err := parseJSONPath(path); err != nil {
			return nil, fmt.Errorf("%q: %w", path, err)
		}
	}
	return paths, nil
}

func parseCommaSeparated(value string, normalize func(string) string) []string {
	parts := strings.Split(value, ",")
	values := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		entry := normalize(strings.TrimSpace(part))
		if entry == "" {
			continue
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		values = append(values, entry)
	}
	return values
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, char := range []byte(name) {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') {
			continue
		}
		switch char {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func normalizeContainerName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(name, "/")
	return name
}

func conflictContainerSummary(routes []Route) string {
	containers := make([]string, 0, len(routes))
	for _, route := range routes {
		containers = append(containers, route.Container)
	}
	sort.Strings(containers)
	return strings.Join(containers, ",")
}
