package router

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/carlos-sarmiento/tambo-router/internal/openai"
	"github.com/carlos-sarmiento/tambo-router/internal/proxy"
)

// voiceRegistryPath reports whether path is the speech voice registry,
// /v1/audio/voices or /v1/audio/voices/{name}, served by sglang-omni and
// vLLM-Omni. Its list and delete requests have no body and its upload body
// has no model field, so the registry names its model in the query string.
func voiceRegistryPath(path string) bool {
	if path == "/v1/audio/voices" {
		return true
	}
	name, ok := strings.CutPrefix(path, "/v1/audio/voices/")
	return ok && name != "" && !strings.Contains(name, "/")
}

// QueryModel returns the model named by the model query parameter on a route
// that carries its model there. The body of such a request is never parsed.
func QueryModel(r *http.Request) (string, bool) {
	if !voiceRegistryPath(r.URL.Path) {
		return "", false
	}
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	return model, model != ""
}

// spoolRawBody copies the request body, as it is and unparsed, into a
// private temporary file and makes the request replay it, like the multipart
// model path does. Reading it all before the backend is dialed is what lets
// an oversized body (r.Body is already capped by MaxBytesReader) be refused
// with 413 rather than reach the backend truncated, and what lets a retry
// send the same bytes again. The caller must invoke cleanup.
func spoolRawBody(r *http.Request) (cleanup func(), err error) {
	cleanup = func() {}
	if r.Body == nil || r.Body == http.NoBody {
		r.Body = http.NoBody
		r.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		r.ContentLength = 0
		return cleanup, nil
	}
	tmp, err := os.CreateTemp("", "tambo-voices-*")
	if err != nil {
		return cleanup, err
	}
	path := tmp.Name()
	cleanup = func() { _ = tmp.Close(); _ = os.Remove(path) }
	n, err := io.Copy(tmp, r.Body)
	_ = r.Body.Close()
	if err != nil {
		return cleanup, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return cleanup, err
	}
	r.Body = tmp
	r.GetBody = func() (io.ReadCloser, error) { return os.Open(path) }
	r.ContentLength = n
	return cleanup, nil
}

// rewriteQueryModel replaces the value of every model parameter in a raw
// query. Every other byte (other parameters, their order and encoding)
// stays as the client sent it.
func rewriteQueryModel(rawQuery, model string) string {
	parts := strings.Split(rawQuery, "&")
	for i, p := range parts {
		key, _, _ := strings.Cut(p, "=")
		if k, err := url.QueryUnescape(key); err == nil && k == "model" {
			parts[i] = key + "=" + url.QueryEscape(model)
		}
	}
	return strings.Join(parts, "&")
}

// serveQueryModel routes a request by its query model. The body is forwarded
// byte for byte; an alias rewrites only the model query parameter.
func (h Handler) serveQueryModel(w http.ResponseWriter, r *http.Request, model string) {
	cleanup, err := spoolRawBody(r)
	defer cleanup()
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			openai.WriteError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", fmt.Sprintf("Request body exceeds Tambo's %d-byte limit.", tooLarge.Limit), "")
			return
		}
		h.log().Warn("request body spool failed", "path", r.URL.Path, "error", err)
		openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Tambo could not read the request body: "+err.Error(), "")
		return
	}
	route, ok := h.Store.Lookup(model)
	if !ok {
		openai.WriteError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", "No Docker-labeled backend is registered for model "+model, "model")
		return
	}
	if route.Conflict {
		openai.WriteError(w, http.StatusServiceUnavailable, "upstream_conflict", "duplicate_model_registration", "Model "+model+" has duplicate Docker label registrations and is unroutable", "model")
		return
	}
	forwarded := model
	if route.TargetModel != "" {
		forwarded = route.TargetModel
	}
	if forwarded != model {
		r.URL.RawQuery = rewriteQueryModel(r.URL.RawQuery, forwarded)
	}
	if h.Slots != nil {
		h.Slots.Counter.Begin()
		defer h.Slots.Counter.End()
	}
	h.Proxy.ServeHTTP(w, r, proxy.Upstream{
		Model: route.Model, Container: route.Container, URL: route.URL, URLString: route.URLString,
		DropHeaders: route.DropHeaders, ForwardedModel: forwarded,
	})
}
