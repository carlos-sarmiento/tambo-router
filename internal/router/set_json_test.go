package router

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/carlos-sarmiento/tambo-router/internal/proxy"
)

func setJSONTestBody(t *testing.T, req *http.Request) map[string]any {
	t.Helper()
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if req.ContentLength != int64(len(got)) {
		t.Fatalf("content length=%d want %d", req.ContentLength, len(got))
	}
	var document map[string]any
	if err := json.Unmarshal(got, &document); err != nil {
		t.Fatalf("invalid JSON %q: %v", got, err)
	}
	return document
}

func mustParseSetJSONValues(t *testing.T, label string) []JSONValueSet {
	t.Helper()
	sets, err := parseSetJSONValues(label)
	if err != nil {
		t.Fatal(err)
	}
	return sets
}

func TestSetJSONValuesSetsOnlyFilteredResponsesTools(t *testing.T) {
	original := `{"model":"m","tools":[{"type":"function","name":"run_code","strict":false},{"type":"function","name":"other","strict":false},{"type":"web_search"}]}`
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(original))
	if err := SetJSONValues(req, mustParseSetJSONValues(t, "tools[?name=run_code].strict=true")); err != nil {
		t.Fatal(err)
	}
	tools := setJSONTestBody(t, req)["tools"].([]any)
	if got := tools[0].(map[string]any)["strict"]; got != true {
		t.Fatalf("run_code strict = %#v, want true", got)
	}
	if got := tools[1].(map[string]any)["strict"]; got != false {
		t.Fatalf("other strict = %#v, want false unchanged", got)
	}
	if _, ok := tools[2].(map[string]any)["strict"]; ok {
		t.Fatalf("non-matching tool gained strict: %#v", tools[2])
	}
}

func TestSetJSONValuesCreatesNestedChatProperty(t *testing.T) {
	original := `{"model":"m","tools":[{"type":"function","function":{"name":"run_code","parameters":{}}},{"type":"function","function":{"name":"other"}}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(original))
	sets := mustParseSetJSONValues(t, "tools[?function.name=run_code].function.strict=true, tools[?name=run_code].strict=true")
	if err := SetJSONValues(req, sets); err != nil {
		t.Fatal(err)
	}
	tools := setJSONTestBody(t, req)["tools"].([]any)
	first := tools[0].(map[string]any)
	if got := first["function"].(map[string]any)["strict"]; got != true {
		t.Fatalf("chat run_code function.strict = %#v, want true", got)
	}
	if _, ok := first["strict"]; ok {
		t.Fatalf("Responses-shaped path matched a chat tool: %#v", first)
	}
	if _, ok := tools[1].(map[string]any)["function"].(map[string]any)["strict"]; ok {
		t.Fatalf("non-matching chat tool gained strict: %#v", tools[1])
	}
}

func TestSetJSONValuesPreservesBodyWhenNothingChanges(t *testing.T) {
	original := []byte("{\n  \"model\": \"m\",\n  \"tools\": [{\"name\": \"run_code\", \"strict\": true}],\n  \"count\": 9007199254740993\n}\n")
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(original))
	sets := mustParseSetJSONValues(t, `tools[?name=run_code].strict=true,absent.parent.key=1,tools[?name=missing].strict=true`)
	if err := SetJSONValues(req, sets); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	if !bytes.Equal(got, original) {
		t.Fatalf("body changed without an effective assignment: got %q want %q", got, original)
	}
	replayed, err := req.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	defer replayed.Close()
	replayedBody, _ := io.ReadAll(replayed)
	if !bytes.Equal(replayedBody, original) {
		t.Fatalf("replayed body changed: got %q want %q", replayedBody, original)
	}
}

func TestSetJSONValuesAcceptsJSONLiterals(t *testing.T) {
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"m","options":{}}`))
	sets := mustParseSetJSONValues(t, `options.n=3,options.s="a=b",options.z=null,$["dotted.key"]=false`)
	if err := SetJSONValues(req, sets); err != nil {
		t.Fatal(err)
	}
	document := setJSONTestBody(t, req)
	options := document["options"].(map[string]any)
	if options["n"] != float64(3) || options["s"] != "a=b" || options["z"] != nil {
		t.Fatalf("literals not assigned: %#v", options)
	}
	if _, ok := options["z"]; !ok {
		t.Fatalf("null literal not assigned: %#v", options)
	}
	if document["dotted.key"] != false {
		t.Fatalf("bracket property not assigned: %#v", document)
	}
}

func TestSetJSONValuesLeavesMultipartBodyUnchanged(t *testing.T) {
	original := "not parsed as JSON"
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", strings.NewReader(original))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	if err := SetJSONValues(req, mustParseSetJSONValues(t, "options.n=1")); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	if string(got) != original {
		t.Fatalf("multipart body changed: got %q want %q", got, original)
	}
}

func TestParseSetJSONValuesRejectsInvalidEntries(t *testing.T) {
	for _, label := range []string{
		"tools[*].strict",            // no value
		"tools[*]=true",              // final segment is not a property
		"tools[0]=true",              // final segment is not a property
		"tools[?name=x]=true",        // final segment is not a property
		"tools[*].strict=yes",        // not a JSON literal
		"tools[*].strict=true false", // two JSON values
		"tools[?name].strict=true",   // filter without a value
		"tools[?a[*]=x].strict=true", // filter path with a wildcard
		"tools[?name=].strict=true",  // empty filter value
		"$..recursive=true",          // unsupported path syntax
	} {
		if _, err := parseSetJSONValues(label); err == nil {
			t.Fatalf("expected %q to be rejected", label)
		}
	}
}

func TestJSONPathFiltersApplyToDropAndMap(t *testing.T) {
	original := `{"tools":[{"name":"run_code","strict":"a","x":1},{"name":"other","strict":"a","x":1}]}`
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(original))
	if err := MapJSONValues(req, []JSONValueMap{{Path: "tools[?name=run_code].strict", From: "a", To: "b"}}); err != nil {
		t.Fatal(err)
	}
	if err := DropJSONPaths(req, []string{"tools[?name=other].x"}); err != nil {
		t.Fatal(err)
	}
	tools := setJSONTestBody(t, req)["tools"].([]any)
	first, second := tools[0].(map[string]any), tools[1].(map[string]any)
	if first["strict"] != "b" || second["strict"] != "a" {
		t.Fatalf("filtered map applied to the wrong tools: %#v", tools)
	}
	if _, ok := second["x"]; ok || first["x"] != float64(1) {
		t.Fatalf("filtered drop applied to the wrong tools: %#v", tools)
	}

	req = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(original))
	if err := DropJSONPaths(req, []string{"tools[?name='other']"}); err != nil {
		t.Fatal(err)
	}
	tools = setJSONTestBody(t, req)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "run_code" {
		t.Fatalf("filtered element drop removed the wrong tools: %#v", tools)
	}
}

func TestBuildSnapshotRegistersSetJSONValues(t *testing.T) {
	snapshot := BuildSnapshot([]Container{{Name: "backend", Labels: map[string]string{
		LabelEnabled: "true", LabelModel: "m", LabelAliases: "alias", LabelPort: "8000",
		LabelSetJSON: "tools[?name=run_code].strict=true, tools[?function.name=run_code].function.strict=true",
	}}})
	for _, model := range []string{"m", "alias", "tambo/alias"} {
		route, ok := snapshot.Routes[model]
		if !ok {
			t.Fatalf("expected route for %q", model)
		}
		if len(route.SetJSON) != 2 || route.SetJSON[0].Path != "tools[?name=run_code].strict" || string(route.SetJSON[0].Value) != "true" {
			t.Fatalf("set JSON values for %q = %#v", model, route.SetJSON)
		}
	}

	invalid := BuildSnapshot([]Container{{Name: "backend", Labels: map[string]string{
		LabelEnabled: "true", LabelModel: "m", LabelPort: "8000", LabelSetJSON: "tools[*].strict=yes",
	}}})
	if len(invalid.Routes) != 0 || len(invalid.Warnings) != 1 {
		t.Fatalf("invalid set label should make the route unavailable with a warning: %#v", invalid)
	}
}

func TestRouteSetsJSONValuesAfterDroppingPaths(t *testing.T) {
	var upstreamBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		upstreamBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	parsed, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	store.Store(Snapshot{Routes: map[string]Route{"m": {
		Model: "m", TargetModel: "m", Container: "backend", URL: parsed, URLString: parsed.String(), Healthy: true,
		DropJSON: []string{"tools[*].strict"},
		SetJSON:  mustParseSetJSONValues(t, "tools[?name=run_code].strict=true"),
	}}, Conflicts: map[string]Conflict{}})
	h := Handler{Store: store, Proxy: proxy.New(2*time.Second, 0, 0, nil)}.Routes()

	body := `{"model":"m","tools":[{"type":"function","name":"run_code","strict":false},{"type":"function","name":"other","strict":true}]}`
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(body))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(upstreamBody, &got); err != nil {
		t.Fatalf("invalid upstream JSON %q: %v", upstreamBody, err)
	}
	tools := got["tools"].([]any)
	if tools[0].(map[string]any)["strict"] != true {
		t.Fatalf("set did not run after drop: %#v", tools[0])
	}
	if _, ok := tools[1].(map[string]any)["strict"]; ok {
		t.Fatalf("dropped strict reappeared on a non-matching tool: %#v", tools[1])
	}
}
