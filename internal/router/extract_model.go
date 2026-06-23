package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
)

var ErrMissingModel = errors.New("request body does not contain a top-level model field")

// ExtractModel reads enough request body to find model while making the original body replayable.
// The caller must invoke cleanup after the request has been proxied.
func ExtractModel(r *http.Request) (model string, cleanup func(), err error) {
	cleanup = func() {}
	contentType := r.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mediaType, "multipart/") {
		return extractMultipartModel(r, params["boundary"])
	}
	return extractJSONModel(r)
}

func extractJSONModel(r *http.Request) (string, func(), error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return "", func() {}, err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.ContentLength = int64(len(body))

	var envelope struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", func() {}, fmt.Errorf("invalid JSON request body: %w", err)
	}
	if strings.TrimSpace(envelope.Model) == "" {
		return "", func() {}, ErrMissingModel
	}
	return envelope.Model, func() {}, nil
}

func extractMultipartModel(r *http.Request, boundary string) (string, func(), error) {
	if boundary == "" {
		return "", func() {}, errors.New("multipart request is missing boundary")
	}

	tmp, err := os.CreateTemp("", "tambo-upload-*")
	if err != nil {
		return "", func() {}, err
	}
	path := tmp.Name()
	cleanup := func() { _ = os.Remove(path) }

	if _, err := io.Copy(tmp, r.Body); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", func() {}, err
	}
	_ = r.Body.Close()
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", func() {}, err
	}

	model, err := readMultipartModel(tmp, boundary)
	if err != nil {
		_ = tmp.Close()
		cleanup()
		return "", func() {}, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", func() {}, err
	}

	r.Body = tmp
	r.GetBody = func() (io.ReadCloser, error) { return os.Open(path) }
	if stat, err := tmp.Stat(); err == nil {
		r.ContentLength = stat.Size()
	}
	return model, cleanup, nil
}

func readMultipartModel(reader io.Reader, boundary string) (string, error) {
	mr := multipart.NewReader(reader, boundary)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		if part.FormName() != "model" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			continue
		}
		value, err := io.ReadAll(io.LimitReader(part, 1<<20))
		_ = part.Close()
		if err != nil {
			return "", err
		}
		model := strings.TrimSpace(string(value))
		if model == "" {
			return "", ErrMissingModel
		}
		return model, nil
	}
	return "", ErrMissingModel
}
