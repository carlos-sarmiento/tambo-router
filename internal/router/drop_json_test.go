package router

import (
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDropJSONPathsPreservesBodyWhenPathsAreAbsent(t *testing.T) {
	original := []byte("{\n  \"model\": \"m\",\n  \"keep\": 9007199254740993\n}\n")
	req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(original))
	if err := DropJSONPaths(req, []string{"absent.path", "messages[*].internal"}); err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("body changed when configured paths were absent: got %q want %q", got, original)
	}
	if req.ContentLength != int64(len(original)) {
		t.Fatalf("content length=%d want %d", req.ContentLength, len(original))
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

func TestDropJSONPathsLeavesMultipartBodyUnchanged(t *testing.T) {
	original := "not parsed as JSON"
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", strings.NewReader(original))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	if err := DropJSONPaths(req, []string{"metadata.internal"}); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	if string(got) != original {
		t.Fatalf("multipart body changed: got %q want %q", got, original)
	}
}

func TestBufferedBodyIsReusedAcrossTransforms(t *testing.T) {
	body := `{"model":"m","keep":1}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	if _, _, err := ExtractModel(req); err != nil {
		t.Fatal(err)
	}
	first, err := readRequestBody(req)
	if err != nil {
		t.Fatal(err)
	}
	// A no-op transform hands the same buffer on instead of copying it.
	if err := DropJSONPaths(req, []string{"absent"}); err != nil {
		t.Fatal(err)
	}
	second, err := readRequestBody(req)
	if err != nil {
		t.Fatal(err)
	}
	if &first[0] != &second[0] {
		t.Fatal("unchanged body was copied between transforms")
	}
	// A partly read body is not reused: the remaining bytes are read as usual.
	setReplayableJSONBody(req, []byte(body))
	if _, err := req.Body.Read(make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	rest, err := readRequestBody(req)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != body[2:] {
		t.Fatalf("rest = %q", rest)
	}
	// The forwarded body and its replay still carry the full bytes.
	setReplayableJSONBody(req, []byte(body))
	got, _ := io.ReadAll(req.Body)
	replay, _ := req.GetBody()
	again, _ := io.ReadAll(replay)
	if string(got) != body || string(again) != body {
		t.Fatalf("body=%q replay=%q", got, again)
	}
}
