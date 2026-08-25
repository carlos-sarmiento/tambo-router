package router

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"
)

func TestRewriteJSONModelPreservesOtherFieldsAndReplay(t *testing.T) {
	original := []byte(`{"model":"alias","messages":[{"role":"user","content":"hi"}],"temperature":0.5}`)
	req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(original))
	req.Header.Set("Content-Type", "application/json")

	if _, cleanup, err := ExtractModel(req); err != nil {
		t.Fatalf("ExtractModel failed: %v", err)
	} else {
		defer cleanup()
	}
	rewriteCleanup, err := RewriteModel(req, "canonical-model")
	defer rewriteCleanup()
	if err != nil {
		t.Fatalf("RewriteModel failed: %v", err)
	}

	rewritten, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read rewritten body: %v", err)
	}
	if req.ContentLength != int64(len(rewritten)) {
		t.Fatalf("content length %d does not match body length %d", req.ContentLength, len(rewritten))
	}
	var envelope struct {
		Model    string          `json:"model"`
		Messages json.RawMessage `json:"messages"`
		Temp     float64         `json:"temperature"`
	}
	if err := json.Unmarshal(rewritten, &envelope); err != nil {
		t.Fatalf("invalid rewritten body %q: %v", rewritten, err)
	}
	if envelope.Model != "canonical-model" {
		t.Fatalf("model=%q want canonical-model", envelope.Model)
	}
	if string(envelope.Messages) != `[{"role":"user","content":"hi"}]` || envelope.Temp != 0.5 {
		t.Fatalf("non-model fields changed: %q", rewritten)
	}

	replayed, err := req.GetBody()
	if err != nil {
		t.Fatalf("GetBody failed: %v", err)
	}
	defer replayed.Close()
	replayedBytes, _ := io.ReadAll(replayed)
	if !bytes.Equal(replayedBytes, rewritten) {
		t.Fatalf("replayed body differs from rewritten body")
	}
}

func TestRewriteMultipartModelPreservesFileAndReplay(t *testing.T) {
	fileBytes := []byte{0x00, 0x01, 0x02, 0xff, 'a', 'u', 'd', 'i', 'o'}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("model", "alias"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", "audio.wav")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(fileBytes); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if _, cleanup, err := ExtractModel(req); err != nil {
		t.Fatalf("ExtractModel failed: %v", err)
	} else {
		defer cleanup()
	}
	rewriteCleanup, err := RewriteModel(req, "canonical-model")
	defer rewriteCleanup()
	if err != nil {
		t.Fatalf("RewriteModel failed: %v", err)
	}

	rewritten, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read rewritten body: %v", err)
	}
	if req.ContentLength != int64(len(rewritten)) {
		t.Fatalf("content length %d does not match body length %d", req.ContentLength, len(rewritten))
	}
	assertMultipartRewritten(t, rewritten, writer.Boundary(), fileBytes)

	replayed, err := req.GetBody()
	if err != nil {
		t.Fatalf("GetBody failed: %v", err)
	}
	defer replayed.Close()
	replayedBytes, _ := io.ReadAll(replayed)
	if !bytes.Equal(replayedBytes, rewritten) {
		t.Fatalf("replayed body differs from rewritten body")
	}
}

func assertMultipartRewritten(t *testing.T, body []byte, boundary string, wantFile []byte) {
	t.Helper()
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	seen := map[string][]byte{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("rewritten multipart unreadable: %v", err)
		}
		content, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			t.Fatalf("read part %q: %v", part.FormName(), err)
		}
		seen[part.FormName()] = content
	}
	if string(seen["model"]) != "canonical-model" {
		t.Fatalf("model part=%q want canonical-model", seen["model"])
	}
	if !bytes.Equal(seen["file"], wantFile) {
		t.Fatalf("file part changed: %v", seen["file"])
	}
}
