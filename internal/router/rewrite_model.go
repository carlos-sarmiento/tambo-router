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

// RewriteModel replaces the model in the replayable request body prepared by
// ExtractModel, so alias requests reach the backend with its canonical
// tambo.model name. The caller must invoke cleanup after the request has been proxied.
func RewriteModel(r *http.Request, model string) (cleanup func(), err error) {
	cleanup = func() {}
	contentType := r.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mediaType, "multipart/") {
		return rewriteMultipartModel(r, params["boundary"], model)
	}
	return cleanup, rewriteJSONModel(r, model)
}

func rewriteJSONModel(r *http.Request, model string) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	_ = r.Body.Close()

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("invalid JSON request body: %w", err)
	}
	encodedModel, err := json.Marshal(model)
	if err != nil {
		return err
	}
	envelope["model"] = encodedModel
	rewritten, err := json.Marshal(envelope)
	if err != nil {
		return err
	}

	r.Body = io.NopCloser(bytes.NewReader(rewritten))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(rewritten)), nil }
	r.ContentLength = int64(len(rewritten))
	return nil
}

func rewriteMultipartModel(r *http.Request, boundary, model string) (func(), error) {
	noop := func() {}
	if boundary == "" {
		return noop, errors.New("multipart request is missing boundary")
	}

	tmp, err := os.CreateTemp("", "tambo-upload-*")
	if err != nil {
		return noop, err
	}
	path := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(path)
	}

	writer := multipart.NewWriter(tmp)
	if err := writer.SetBoundary(boundary); err != nil {
		cleanup()
		return noop, err
	}
	reader := multipart.NewReader(r.Body, boundary)
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			cleanup()
			return noop, err
		}
		dst, err := writer.CreatePart(part.Header)
		if err != nil {
			_ = part.Close()
			cleanup()
			return noop, err
		}
		if part.FormName() == "model" && part.FileName() == "" {
			if _, err = io.Copy(io.Discard, part); err == nil {
				_, err = io.WriteString(dst, model)
			}
		} else {
			_, err = io.Copy(dst, part)
		}
		_ = part.Close()
		if err != nil {
			cleanup()
			return noop, err
		}
	}
	if err := writer.Close(); err != nil {
		cleanup()
		return noop, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return noop, err
	}

	r.Body = tmp
	r.GetBody = func() (io.ReadCloser, error) { return os.Open(path) }
	if stat, err := tmp.Stat(); err == nil {
		r.ContentLength = stat.Size()
	}
	return cleanup, nil
}
