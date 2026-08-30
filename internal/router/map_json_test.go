package router

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestMapJSONValuesRewritesMatchingString(t *testing.T) {
	original := []byte(`{"model":"m","reasoning":{"effort":"high","context":"all_turns"}}`)
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(original))
	if err := MapJSONValues(req, []JSONValueMap{{Path: "reasoning.effort", From: "high", To: "xhigh"}}); err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(got, &document); err != nil {
		t.Fatal(err)
	}
	reasoning, ok := document["reasoning"].(map[string]any)
	if !ok || reasoning["effort"] != "xhigh" {
		t.Fatalf("effort not mapped: %q", got)
	}
	if reasoning["context"] != "all_turns" {
		t.Fatalf("sibling value changed: %q", got)
	}
	if req.ContentLength != int64(len(got)) {
		t.Fatalf("content length=%d want %d", req.ContentLength, len(got))
	}
	replayed, err := req.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	defer replayed.Close()
	replayedBody, _ := io.ReadAll(replayed)
	if !bytes.Equal(replayedBody, got) {
		t.Fatalf("replayed body differs: got %q want %q", replayedBody, got)
	}
}

func TestMapJSONValuesPreservesBodyWithoutExactMatch(t *testing.T) {
	original := []byte("{\n  \"reasoning\": {\"effort\": \"medium\"},\n  \"count\": 9007199254740993\n}\n")
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(original))
	mappings := []JSONValueMap{
		{Path: "reasoning.effort", From: "high", To: "xhigh"},
		{Path: "absent.path", From: "a", To: "b"},
		{Path: "count", From: "9007199254740993", To: "0"},
	}
	if err := MapJSONValues(req, mappings); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	if !bytes.Equal(got, original) {
		t.Fatalf("body changed without an exact string match: got %q want %q", got, original)
	}
}

func TestMapJSONValuesAppliesThroughWildcards(t *testing.T) {
	original := []byte(`{"tools":[{"mode":"strict"},{"mode":"loose"},{"other":true}]}`)
	req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(original))
	if err := MapJSONValues(req, []JSONValueMap{{Path: "tools[*].mode", From: "strict", To: "lenient"}}); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	var document struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(got, &document); err != nil {
		t.Fatal(err)
	}
	modes := []any{document.Tools[0]["mode"], document.Tools[1]["mode"]}
	if !reflect.DeepEqual(modes, []any{"lenient", "loose"}) {
		t.Fatalf("wildcard mapping produced %v", modes)
	}
}

func TestMapJSONValuesLeavesMultipartBodyUnchanged(t *testing.T) {
	original := "not parsed as JSON"
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", strings.NewReader(original))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	if err := MapJSONValues(req, []JSONValueMap{{Path: "model", From: "a", To: "b"}}); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	if string(got) != original {
		t.Fatalf("multipart body changed: got %q want %q", got, original)
	}
}

func TestParseMapJSONValues(t *testing.T) {
	mappings, err := parseMapJSONValues("reasoning.effort:high=xhigh, reasoning.effort:max=xhigh")
	if err != nil {
		t.Fatal(err)
	}
	want := []JSONValueMap{
		{Path: "reasoning.effort", From: "high", To: "xhigh"},
		{Path: "reasoning.effort", From: "max", To: "xhigh"},
	}
	if !reflect.DeepEqual(mappings, want) {
		t.Fatalf("parsed %v want %v", mappings, want)
	}

	for _, invalid := range []string{"no-separators", "path:=empty-from", ":high=xhigh", "bad..path:a=b"} {
		if _, err := parseMapJSONValues(invalid); err == nil {
			t.Fatalf("entry %q parsed without error", invalid)
		}
	}
}
