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
	}

	falseSnapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{LabelToolCall: "false"})}})
	if route := falseSnapshot.Routes["m"]; route.ToolCall == nil || *route.ToolCall {
		t.Fatalf("tool_call=false parsed as %v", route.ToolCall)
	}
}

func TestBuildSnapshotModelTypeLabelsAreOptional(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelInputModalities: " , ", LabelToolCall: " ",
	})}})
	route := snapshot.Routes["m"]
	if len(snapshot.Warnings) != 0 || route.InputModalities != nil || route.OutputModalities != nil || route.ToolCall != nil {
		t.Fatalf("blank labels should be unset: %#v warnings=%#v", route, snapshot.Warnings)
	}
}

func TestBuildSnapshotInvalidModelTypeLabelsWarnButStayRoutable(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelInputModalities:  "text,hologram",
		LabelOutputModalities: "image",
		LabelToolCall:         "yes",
	})}})
	if len(snapshot.Warnings) != 2 {
		t.Fatalf("expected one warning per invalid label, got %#v", snapshot.Warnings)
	}
	for _, warning := range snapshot.Warnings {
		if warning.Container != "backend" {
			t.Fatalf("warning lacks container: %#v", warning)
		}
	}
	joined := snapshot.Warnings[0].Message + "\n" + snapshot.Warnings[1].Message
	if !strings.Contains(joined, LabelInputModalities) || !strings.Contains(joined, `"hologram"`) ||
		!strings.Contains(joined, LabelToolCall) || !strings.Contains(joined, `"yes"`) {
		t.Fatalf("unexpected warning messages: %s", joined)
	}
	for _, model := range []string{"m", "a", "tambo/a"} {
		route, ok := snapshot.Routes[model]
		if !ok {
			t.Fatalf("invalid metadata label dropped route %q", model)
		}
		if route.InputModalities != nil || route.ToolCall != nil {
			t.Fatalf("invalid labels should be ignored: %#v", route)
		}
		if got := strings.Join(route.OutputModalities, ","); got != "image" {
			t.Fatalf("valid label should still apply, got %q", got)
		}
	}
}

func TestFillModelTypePrecedence(t *testing.T) {
	yes, no := true, false
	route := Route{InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"}, ToolCall: &yes}
	tests := []struct {
		name  string
		route Route
		entry map[string]any
		want  map[string]any
	}{
		{
			name:  "labels fill when sources lack fields",
			route: route,
			entry: map[string]any{},
			want: map[string]any{
				"tool_call":  true,
				"modalities": map[string]any{"input": []any{"text", "image"}, "output": []any{"text"}},
			},
		},
		{
			name:  "source values win",
			route: route,
			entry: map[string]any{
				"tool_call":  false,
				"modalities": map[string]any{"input": []any{"audio"}, "output": []any{"embedding"}},
			},
			want: map[string]any{
				"tool_call":  false,
				"modalities": map[string]any{"input": []any{"audio"}, "output": []any{"embedding"}},
			},
		},
		{
			name:  "partial modalities filled per side",
			route: route,
			entry: map[string]any{"modalities": map[string]any{"input": []any{"audio"}}},
			want: map[string]any{
				"tool_call":  true,
				"modalities": map[string]any{"input": []any{"audio"}, "output": []any{"text"}},
			},
		},
		{
			name:  "null counts as missing, empty list does not",
			route: route,
			entry: map[string]any{"tool_call": nil, "modalities": map[string]any{"input": []any{}, "output": nil}},
			want: map[string]any{
				"tool_call":  true,
				"modalities": map[string]any{"input": []any{}, "output": []any{"text"}},
			},
		},
		{
			name:  "unrecognized modalities shape is kept",
			route: route,
			entry: map[string]any{"modalities": "text"},
			want:  map[string]any{"tool_call": true, "modalities": "text"},
		},
		{
			name:  "one label side only",
			route: Route{OutputModalities: []string{"image"}, ToolCall: &no},
			entry: map[string]any{},
			want:  map[string]any{"tool_call": false, "modalities": map[string]any{"output": []any{"image"}}},
		},
		{
			name:  "no labels adds nothing",
			route: Route{},
			entry: map[string]any{"owned_by": "vllm"},
			want:  map[string]any{"owned_by": "vllm"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fillModelType(tc.entry, tc.route)
			if got, want := roundTrip(t, tc.entry), roundTrip(t, tc.want); !reflect.DeepEqual(got, want) {
				t.Fatalf("entry = %#v, want %#v", got, want)
			}
		})
	}
}

// TestModelsEndpointLabelsFillAfterBackendAndModelsDev drives /v1/models
// through the real metadata catalog: backend first, models.dev second, labels
// last, with every alias of the container carrying the same result.
func TestModelsEndpointLabelsFillAfterBackendAndModelsDev(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[
				{"id":"known","owned_by":"vllm"},
				{"id":"partial","owned_by":"vllm","modalities":{"input":["text","image"]}},
				{"id":"local","owned_by":"local-engine"}
			]}`)
		case "/catalog":
			fmt.Fprint(w, `{"test":{"models":{"known":{"id":"known","tool_call":false,"modalities":{"input":["text"],"output":["embedding"]}}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	backend, _ := url.Parse(server.URL)
	catalog := modelmetadata.New(nil)
	catalog.Client = server.Client()
	catalog.ModelsDevURL = server.URL + "/catalog"

	labels := map[string]string{
		LabelInputModalities: "text,audio", LabelOutputModalities: "text", LabelToolCall: "true",
	}
	var containers []Container
	for _, model := range []string{"known", "partial", "local"} {
		containerLabels := map[string]string{LabelEnabled: "true", LabelModel: model, LabelAliases: model + "-alias", LabelPort: "8000"}
		for key, value := range labels {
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
		// models.dev supplies both fields, so the labels are ignored.
		"known": {"tool_call": false, "modalities": map[string]any{"input": []any{"text"}, "output": []any{"embedding"}}},
		// The backend supplies input only; the labels fill output and tool_call.
		"partial": {"tool_call": true, "modalities": map[string]any{"input": []any{"text", "image"}, "output": []any{"text"}}},
		// Neither source knows the local name; the labels fill everything.
		"local": {"tool_call": true, "modalities": map[string]any{"input": []any{"text", "audio"}, "output": []any{"text"}}},
	}
	if len(entries) != 9 {
		t.Fatalf("expected 9 entries, got %d: %s", len(entries), rr.Body.String())
	}
	for model, fields := range want {
		for _, id := range []string{model, model + "-alias", "tambo/" + model + "-alias"} {
			entry := entries[id]
			if entry == nil {
				t.Fatalf("missing entry %q", id)
			}
			for key, value := range fields {
				if !reflect.DeepEqual(entry[key], value) {
					t.Fatalf("%s %s = %#v, want %#v", id, key, entry[key], value)
				}
			}
		}
	}
}

func TestDownstreamsReportsModelTypeLabels(t *testing.T) {
	store := NewStore()
	store.Store(BuildSnapshot([]Container{{Name: "backend", Labels: typedLabels(map[string]string{
		LabelInputModalities: "image", LabelOutputModalities: "image", LabelToolCall: "false",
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
			!reflect.DeepEqual(route["output_modalities"], []any{"image"}) || route["tool_call"] != false {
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
