package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/carlos-sarmiento/tambo-router/internal/modelmetadata"
)

func typedLabels(extra map[string]string) map[string]string {
	labels := map[string]string{LabelEnabled: "true", LabelModel: "m", LabelAliases: "a", LabelPort: "8000"}
	for key, value := range extra {
		labels[key] = value
	}
	return labels
}

func TestBuildSnapshotParsesModelTypeLabelsForEveryRoute(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelInputModalities:  " Text, image, ,text",
		LabelOutputModalities: "text",
		LabelToolCall:         " TRUE ",
		LabelReasoningEffort:  " Off, LOW, none,medium,xhigh,low ",
	})}})
	if len(snapshot.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %#v", snapshot.Warnings)
	}
	for _, model := range []string{"m", "a", "tambo/a"} {
		route, ok := snapshot.Routes[model]
		if !ok {
			t.Fatalf("expected route for %q", model)
		}
		if got := strings.Join(route.InputModalities, ","); got != "text,image" {
			t.Fatalf("%s input modalities = %q", model, got)
		}
		if got := strings.Join(route.OutputModalities, ","); got != "text" {
			t.Fatalf("%s output modalities = %q", model, got)
		}
		if route.ToolCall == nil || !*route.ToolCall {
			t.Fatalf("%s tool_call = %v", model, route.ToolCall)
		}
		if !reflect.DeepEqual(route.ReasoningEffort, []string{"none", "low", "medium", "xhigh"}) {
			t.Fatalf("%s reasoning_effort = %#v", model, route.ReasoningEffort)
		}
	}

	falseSnapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{LabelToolCall: "false"})}})
	if route := falseSnapshot.Routes["m"]; route.ToolCall == nil || *route.ToolCall {
		t.Fatalf("tool_call=false parsed as %v", route.ToolCall)
	}
}

func TestBuildSnapshotModelTypeLabelsAreOptional(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelInputModalities: " , ", LabelToolCall: " ", LabelReasoningEffort: " , ",
	})}})
	route := snapshot.Routes["m"]
	if len(snapshot.Warnings) != 0 || route.InputModalities != nil || route.OutputModalities != nil || route.ToolCall != nil || route.ReasoningEffort != nil {
		t.Fatalf("blank labels should be unset: %#v warnings=%#v", route, snapshot.Warnings)
	}
}

func TestBuildSnapshotInvalidModelTypeLabelsWarnButStayRoutable(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelInputModalities:  "text,hologram",
		LabelOutputModalities: "image",
		LabelToolCall:         "yes",
		LabelReasoningEffort:  "low,typo",
	})}})
	if len(snapshot.Warnings) != 3 {
		t.Fatalf("expected one warning per invalid label, got %#v", snapshot.Warnings)
	}
	for _, warning := range snapshot.Warnings {
		if warning.Container != "backend" {
			t.Fatalf("warning lacks container: %#v", warning)
		}
	}
	var messages []string
	for _, warning := range snapshot.Warnings {
		messages = append(messages, warning.Message)
	}
	joined := strings.Join(messages, "\n")
	if !strings.Contains(joined, LabelInputModalities) || !strings.Contains(joined, `"hologram"`) ||
		!strings.Contains(joined, LabelToolCall) || !strings.Contains(joined, `"yes"`) ||
		!strings.Contains(joined, LabelReasoningEffort) || !strings.Contains(joined, `"typo"`) {
		t.Fatalf("unexpected warning messages: %s", joined)
	}
	for _, model := range []string{"m", "a", "tambo/a"} {
		route, ok := snapshot.Routes[model]
		if !ok {
			t.Fatalf("invalid metadata label dropped route %q", model)
		}
		if route.InputModalities != nil || route.ToolCall != nil || route.ReasoningEffort != nil {
			t.Fatalf("invalid labels should be ignored: %#v", route)
		}
		if got := strings.Join(route.OutputModalities, ","); got != "image" {
			t.Fatalf("valid label should still apply, got %q", got)
		}
	}
}

func TestApplyModelTypePrecedence(t *testing.T) {
	yes, no := true, false
	route := Route{InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"}, ToolCall: &yes}
	tests := []struct {
		name  string
		route Route
		entry map[string]any
		want  map[string]any
	}{
		{
			name:  "labels build fields sources lack",
			route: route,
			entry: map[string]any{},
			want: map[string]any{
				"tool_call":  true,
				"modalities": map[string]any{"input": []any{"text", "image"}, "output": []any{"text"}},
			},
		},
		{
			name:  "defined labels override source values",
			route: route,
			entry: map[string]any{
				"tool_call":  false,
				"modalities": map[string]any{"input": []any{"audio"}, "output": []any{"embedding"}, "extra": "kept"},
			},
			want: map[string]any{
				"tool_call":  true,
				"modalities": map[string]any{"input": []any{"text", "image"}, "output": []any{"text"}, "extra": "kept"},
			},
		},
		{
			name:  "one modality label keeps the other source side",
			route: Route{OutputModalities: []string{"embedding"}},
			entry: map[string]any{
				"tool_call":  true,
				"modalities": map[string]any{"input": []any{"text"}, "output": []any{"text"}},
			},
			want: map[string]any{
				"tool_call":  true,
				"modalities": map[string]any{"input": []any{"text"}, "output": []any{"embedding"}},
			},
		},
		{
			name:  "null modalities are built",
			route: Route{InputModalities: []string{"image"}},
			entry: map[string]any{"modalities": nil},
			want:  map[string]any{"modalities": map[string]any{"input": []any{"image"}}},
		},
		{
			name:  "non-map modalities are replaced when a label is set",
			route: Route{OutputModalities: []string{"image"}, ToolCall: &no},
			entry: map[string]any{"modalities": "text", "tool_call": nil},
			want:  map[string]any{"tool_call": false, "modalities": map[string]any{"output": []any{"image"}}},
		},
		{
			name:  "tool_call label alone leaves modalities untouched",
			route: Route{ToolCall: &no},
			entry: map[string]any{"tool_call": true, "modalities": "text"},
			want:  map[string]any{"tool_call": false, "modalities": "text"},
		},
		{
			name:  "no labels leave source values untouched, including null",
			route: Route{},
			entry: map[string]any{
				"owned_by": "vllm", "tool_call": nil,
				"modalities": map[string]any{"input": []any{}, "output": nil},
			},
			want: map[string]any{
				"owned_by": "vllm", "tool_call": nil,
				"modalities": map[string]any{"input": []any{}, "output": nil},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			applyModelType(tc.entry, tc.route)
			if got, want := roundTrip(t, tc.entry), roundTrip(t, tc.want); !reflect.DeepEqual(got, want) {
				t.Fatalf("entry = %#v, want %#v", got, want)
			}
		})
	}
}

// TestModelsEndpointLabelsOverrideBackendAndModelsDev drives /v1/models
// through the real metadata catalog: backend first, models.dev second, and
// defined labels last, with every alias of the container carrying the result.
func TestModelsEndpointLabelsOverrideBackendAndModelsDev(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[
				{"id":"corrected","owned_by":"vllm","reasoning":false,"reasoning_options":[{"type":"toggle"}]},
				{"id":"partial","owned_by":"vllm","modalities":{"input":["text","image"]}},
				{"id":"local","owned_by":"local-engine"},
				{"id":"untouched","owned_by":"vllm","tool_call":null}
			]}`)
		case "/catalog":
			fmt.Fprint(w, `{"test":{"models":{
				"corrected":{"id":"corrected","tool_call":true,"modalities":{"input":["text"],"output":["text"]}},
				"untouched":{"id":"untouched","tool_call":true,"modalities":{"input":["text"],"output":["text"]},"reasoning":true,"reasoning_options":[{"type":"effort","values":["high"]}]},
				"partial":{"id":"partial","reasoning":true,"reasoning_options":[{"type":"toggle"}]},
				"local":{"id":"local","reasoning":true,"reasoning_options":[{"type":"effort","values":["high"]}]}
			}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	backend, _ := url.Parse(server.URL)
	catalog := modelmetadata.New(nil)
	catalog.Client = server.Client()
	catalog.ModelsDevURL = server.URL + "/catalog"

	labels := map[string]map[string]string{
		"corrected": {LabelOutputModalities: "embedding", LabelToolCall: "false", LabelReasoningEffort: "off,low,medium,xhigh"},
		"partial":   {LabelOutputModalities: "text", LabelToolCall: "true", LabelReasoningEffort: "none"},
		"local":     {LabelInputModalities: "text,audio", LabelOutputModalities: "text", LabelToolCall: "true", LabelReasoningEffort: "low,medium"},
		"untouched": {},
	}
	var containers []Container
	for model, extra := range labels {
		containerLabels := map[string]string{LabelEnabled: "true", LabelModel: model, LabelAliases: model + "-alias", LabelPort: "8000"}
		for key, value := range extra {
			containerLabels[key] = value
		}
		containers = append(containers, Container{Name: model, Labels: containerLabels})
	}
	snapshot := BuildSnapshot(containers)
	for id, route := range snapshot.Routes {
		route.URL, route.URLString = backend, backend.String()
		snapshot.Routes[id] = route
	}
	store := NewStore()
	store.Store(snapshot)

	rr := httptest.NewRecorder()
	Handler{Store: store, ModelMetadata: catalog}.Routes().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	entries := map[string]map[string]any{}
	for _, entry := range body.Data {
		entries[entry["id"].(string)] = entry
	}
	want := map[string]map[string]any{
		// models.dev says text/true; the labels correct output and tool_call
		// and keep models.dev's input side.
		"corrected": {
			"tool_call":         false,
			"modalities":        map[string]any{"input": []any{"text"}, "output": []any{"embedding"}},
			"reasoning":         true,
			"reasoning_options": []any{map[string]any{"type": "effort", "values": []any{"none", "low", "medium", "xhigh"}}},
		},
		// The backend supplies input only; the labels add output and tool_call.
		"partial": {
			"tool_call":  true,
			"modalities": map[string]any{"input": []any{"text", "image"}, "output": []any{"text"}},
			"reasoning":  false,
		},
		// Neither source knows the local name; the labels supply everything.
		"local": {
			"tool_call":         true,
			"modalities":        map[string]any{"input": []any{"text", "audio"}, "output": []any{"text"}},
			"reasoning":         true,
			"reasoning_options": []any{map[string]any{"type": "effort", "values": []any{"low", "medium"}}},
		},
		// No labels: the backend's null tool_call and models.dev's modalities
		// pass through unchanged.
		"untouched": {
			"tool_call":         nil,
			"modalities":        map[string]any{"input": []any{"text"}, "output": []any{"text"}},
			"reasoning":         true,
			"reasoning_options": []any{map[string]any{"type": "effort", "values": []any{"high"}}},
		},
	}
	if len(entries) != 3*len(want) {
		t.Fatalf("expected %d entries, got %d: %s", 3*len(want), len(entries), rr.Body.String())
	}
	for model, fields := range want {
		for _, id := range []string{model, model + "-alias", "tambo/" + model + "-alias"} {
			entry := entries[id]
			if entry == nil {
				t.Fatalf("missing entry %q", id)
			}
			for key, value := range fields {
				got, ok := entry[key]
				if !ok || !reflect.DeepEqual(got, value) {
					t.Fatalf("%s %s = %#v (present=%v), want %#v", id, key, got, ok, value)
				}
			}
			if model == "partial" {
				if _, ok := entry["reasoning_options"]; ok {
					t.Fatalf("%s disabled reasoning kept upstream options: %#v", id, entry)
				}
			}
		}
	}
}

func TestDownstreamsReportsModelTypeLabels(t *testing.T) {
	store := NewStore()
	store.Store(BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelInputModalities: "image", LabelOutputModalities: "image", LabelToolCall: "false", LabelReasoningEffort: "off,low",
	})}}))
	rr := httptest.NewRecorder()
	Handler{Store: store}.Routes().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health/downstreams", nil))
	var body struct {
		Routes []map[string]any `json:"routes"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Routes) != 3 {
		t.Fatalf("expected 3 routes: %s", rr.Body.String())
	}
	for _, route := range body.Routes {
		if !reflect.DeepEqual(route["input_modalities"], []any{"image"}) ||
			!reflect.DeepEqual(route["output_modalities"], []any{"image"}) || route["tool_call"] != false ||
			!reflect.DeepEqual(route["reasoning_effort"], []any{"none", "low"}) {
			t.Fatalf("route lacks model-type labels: %#v", route)
		}
	}
}

func roundTrip(t *testing.T, value map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
