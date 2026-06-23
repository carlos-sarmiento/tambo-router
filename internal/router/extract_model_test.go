package router

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"
)

func TestJSONModelExtractionPreservesBody(t *testing.T) {
	original := []byte(`{"model":"qwen3-32b","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(original))
	req.Header.Set("Content-Type", "application/json")

	model, cleanup, err := ExtractModel(req)
	defer cleanup()
	if err != nil {
		t.Fatalf("ExtractModel failed: %v", err)
	}
	if model != "qwen3-32b" {
		t.Fatalf("unexpected model %q", model)
	}
	preserved, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read preserved body: %v", err)
	}
	if !bytes.Equal(preserved, original) {
		t.Fatalf("body changed: %q != %q", preserved, original)
	}
	replayed, err := req.GetBody()
	if err != nil {
		t.Fatalf("GetBody failed: %v", err)
	}
	defer replayed.Close()
	replayedBytes, _ := io.ReadAll(replayed)
	if !bytes.Equal(replayedBytes, original) {
		t.Fatalf("replayed body changed")
	}
}

func TestMultipartModelExtractionPreservesBodyAndFile(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("model", "whisper-large"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", "audio.wav")
	if err != nil {
		t.Fatal(err)
	}
	fileBytes := []byte{0x00, 0x01, 0x02, 0xff, 'a', 'u', 'd', 'i', 'o'}
	if _, err := part.Write(fileBytes); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	original := append([]byte(nil), body.Bytes()...)

	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", bytes.NewReader(original))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	model, cleanup, err := ExtractModel(req)
	defer cleanup()
	if err != nil {
		t.Fatalf("ExtractModel failed: %v", err)
	}
	if model != "whisper-large" {
		t.Fatalf("unexpected model %q", model)
	}
	preserved, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read preserved multipart: %v", err)
	}
	if !bytes.Equal(preserved, original) {
		t.Fatalf("multipart body changed")
	}
}
