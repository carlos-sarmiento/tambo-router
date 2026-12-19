package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/carlos-sarmiento/tambo-router/internal/auth"
	"github.com/carlos-sarmiento/tambo-router/internal/proxy"
)

type modelMetadataSourceFunc func(context.Context, *url.URL, string) map[string]any

func (f modelMetadataSourceFunc) ModelMetadata(ctx context.Context, backend *url.URL, id string) map[string]any {
	return f(ctx, backend, id)
}

func TestBearerTokenAuthentication(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"ok":true}`)) }))
	defer upstream.Close()
	h := testHandler(t, upstream.URL, "secret", 0)

	for _, tc := range []struct {
		name   string
		auth   string
		status int
	}{
		{name: "missing", status: http.StatusUnauthorized},
		{name: "wrong", auth: "Bearer nope", status: http.StatusUnauthorized},
		{name: "right", auth: "Bearer secret", status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", rr.Code, tc.status, rr.Body.String())
			}
		})
	}
}

func TestAuthorizationIsNotForwardedToBackend(t *testing.T) {
	var got []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	for _, voices := range []bool{false, true} {
		got = []string{"unset"}
		h := testHandler(t, upstream.URL, "secret", 0)
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		if voices {
			req = httptest.NewRequest("GET", "/v1/audio/voices?model=m", nil)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("voices=%v status=%d body=%s", voices, rr.Code, rr.Body.String())
		}
		if len(got) != 0 {
			t.Fatalf("voices=%v: backend received Authorization %q", voices, got)
		}
	}
}

func TestDownstreamsRequiresTokenWhenConfigured(t *testing.T) {
	h := testHandler(t, "http://example.local:8000", "secret", 0)
	for _, tc := range []struct {
		path, auth string
		status     int
	}{
		{path: "/health", status: http.StatusOK},
		{path: "/health/downstreams", status: http.StatusUnauthorized},
		{path: "/health/downstreams", auth: "Bearer wrong", status: http.StatusUnauthorized},
		{path: "/health/downstreams", auth: "Bearer secret", status: http.StatusOK},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != tc.status {
			t.Fatalf("%s auth=%q: status=%d want=%d", tc.path, tc.auth, rr.Code, tc.status)
		}
		if rr.Code == http.StatusUnauthorized && strings.Contains(rr.Body.String(), "container-m") {
			t.Fatalf("unauthorized response leaks routes: %s", rr.Body.String())
		}
	}
	// Without a token Tambo is an open proxy by design, and downstreams stays open too.
	open := testHandler(t, "http://example.local:8000", "", 0)
	rr := httptest.NewRecorder()
	open.ServeHTTP(rr, httptest.NewRequest("GET", "/health/downstreams", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "container-m") {
		t.Fatalf("open downstreams: %d %s", rr.Code, rr.Body.String())
	}
}

func TestModelsEndpointReturnsDiscoveredModels(t *testing.T) {
	h := testHandler(t, "http://example.local:8000", "", 0)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/models", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data) != 1 || body.Data[0].ID != "m" {
		t.Fatalf("unexpected models response: %s", rr.Body.String())
	}
}

func TestModelsEndpointCopiesRichCanonicalMetadataToAliases(t *testing.T) {
	parsed, _ := url.Parse("http://backend:8000")
	store := NewStore()
	snapshot := BuildSnapshot([]Container{{
		Name: "backend",
		Labels: map[string]string{
			LabelEnabled: "true", LabelModel: "canonical-model",
			LabelAliases: "openai/gpt-5", LabelPort: "8000",
		},
	}})
	for id, route := range snapshot.Routes {
		route.URL, route.URLString = parsed, parsed.String()
		snapshot.Routes[id] = route
	}
	store.Store(snapshot)
	source := modelMetadataSourceFunc(func(_ context.Context, backend *url.URL, id string) map[string]any {
		if backend.String() != parsed.String() || id != "canonical-model" {
			t.Fatalf("metadata lookup backend=%v id=%q", backend, id)
		}
		return map[string]any{
			"id": "canonical-model", "reasoning": true,
			"limit":              map[string]any{"context": float64(32768)},
			"provider_extension": map[string]any{"nested": "kept"},
		}
	})
	h := Handler{Store: store, ModelMetadata: source}.Routes()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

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
	for _, id := range []string{"canonical-model", "openai/gpt-5", "tambo/openai/gpt-5"} {
		entry := entries[id]
		if entry == nil || entry["reasoning"] != true || entry["object"] != "model" {
			t.Fatalf("%s metadata = %#v", id, entry)
		}
		if entry["limit"].(map[string]any)["context"] != float64(32768) ||
			entry["provider_extension"].(map[string]any)["nested"] != "kept" {
			t.Fatalf("%s lost nested metadata: %#v", id, entry)
		}
	}
}

func TestAliasRequestRewritesModelToCanonical(t *testing.T) {
	for _, tc := range []struct {
		name          string
		requestModel  string
		wantRewritten bool
	}{
		{name: "raw alias", requestModel: "openai/gpt-5", wantRewritten: true},
		{name: "prefixed alias", requestModel: "tambo/openai/gpt-5", wantRewritten: true},
		{name: "canonical model", requestModel: "canonical-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var receivedBody []byte
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				receivedBody = body
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer upstream.Close()

			h := aliasTestHandler(t, upstream.URL)
			sentBody := `{"model":"` + tc.requestModel + `","messages":[{"role":"user","content":"hi"}],"temperature":0.5}`
			rr := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(sentBody))
			req.Header.Set("Content-Type", "application/json")
			h.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := rr.Header().Get(proxy.ModelHeader); got != "canonical-model" {
				t.Fatalf("%s=%q want canonical-model", proxy.ModelHeader, got)
			}
			if !tc.wantRewritten {
				if string(receivedBody) != sentBody {
					t.Fatalf("canonical request body changed: got %q want %q", receivedBody, sentBody)
				}
				return
			}
			var forwarded struct {
				Model    string          `json:"model"`
				Messages json.RawMessage `json:"messages"`
				Temp     float64         `json:"temperature"`
			}
			if err := json.Unmarshal(receivedBody, &forwarded); err != nil {
				t.Fatalf("invalid forwarded body %q: %v", receivedBody, err)
			}
			if forwarded.Model != "canonical-model" {
				t.Fatalf("proxied model=%q want canonical-model", forwarded.Model)
			}
			if string(forwarded.Messages) != `[{"role":"user","content":"hi"}]` || forwarded.Temp != 0.5 {
				t.Fatalf("non-model fields not preserved: %q", receivedBody)
			}
		})
	}
}

func TestBackendModelHeaderPassesThrough(t *testing.T) {
	// The deepest hop that knows the model sets the header; Tambo only fills
	// it in when the backend did not.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(proxy.ModelHeader, "backend-reported")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	h := aliasTestHandler(t, upstream.URL)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-5"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)

	if got := rr.Header().Values(proxy.ModelHeader); len(got) != 1 || got[0] != "backend-reported" {
		t.Fatalf("%s=%q want the backend's value only", proxy.ModelHeader, got)
	}
}

func TestAliasRequestRewritesMultipartModelField(t *testing.T) {
	fileBytes := []byte{0x00, 0x01, 0x02, 0xff, 'a', 'u', 'd', 'i', 'o'}
	var receivedModel string
	var receivedFile []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		receivedModel = r.FormValue("model")
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		receivedFile, _ = io.ReadAll(file)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("model", "tambo/openai/gpt-5"); err != nil {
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

	h := aliasTestHandler(t, upstream.URL)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if receivedModel != "canonical-model" {
		t.Fatalf("proxied multipart model=%q want canonical-model", receivedModel)
	}
	if !bytes.Equal(receivedFile, fileBytes) {
		t.Fatalf("file part not preserved: %v", receivedFile)
	}
}

func aliasTestHandler(t *testing.T, upstreamURL string) http.Handler {
	t.Helper()
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	snapshot := BuildSnapshot([]Container{{
		Name: "container-m",
		Labels: map[string]string{
			LabelEnabled: "true",
			LabelModel:   "canonical-model",
			LabelAliases: "openai/gpt-5",
			LabelPort:    parsed.Port(),
		},
	}})
	for model, route := range snapshot.Routes {
		route.URL = parsed
		route.URLString = parsed.String()
		snapshot.Routes[model] = route
	}
	store.Store(snapshot)
	return Handler{Store: store, Proxy: proxy.New(2*time.Second, 0, time.Millisecond, nil)}.Routes()
}

func TestOversizedRequestBodyReturns413WithoutProxying(t *testing.T) {
	proxied := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxied = true }))
	defer upstream.Close()
	parsed, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	store.Store(Snapshot{Routes: map[string]Route{"m": {Model: "m", Container: "container-m", URL: parsed, URLString: parsed.String(), Healthy: true}}, Conflicts: map[string]Conflict{}})
	h := Handler{Store: store, Proxy: proxy.New(2*time.Second, 0, time.Millisecond, nil), MaxRequestBodyBytes: 64}.Routes()

	for _, tc := range []struct {
		name, contentType, body, target string
		status                          int
	}{
		{name: "json within limit", contentType: "application/json", body: `{"model":"m"}`, status: http.StatusOK},
		{name: "voice upload within limit", target: "/v1/audio/voices?model=m", contentType: "multipart/form-data; boundary=b", body: "--b\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\nv\r\n--b--\r\n", status: http.StatusOK},
		{name: "voice upload over limit", target: "/v1/audio/voices?model=m", contentType: "multipart/form-data; boundary=b", body: "--b\r\nContent-Disposition: form-data; name=\"audio_sample\"\r\n\r\n" + strings.Repeat("x", 100) + "\r\n--b--\r\n", status: http.StatusRequestEntityTooLarge},
		{name: "json over limit", contentType: "application/json", body: `{"model":"m","pad":"` + strings.Repeat("x", 100) + `"}`, status: http.StatusRequestEntityTooLarge},
		{name: "multipart over limit", contentType: "multipart/form-data; boundary=b", body: "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm\r\n--b\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n" + strings.Repeat("x", 100) + "\r\n--b--\r\n", status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxied = false
			target := tc.target
			if target == "" {
				target = "/v1/chat/completions"
			}
			req := httptest.NewRequest("POST", target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", rr.Code, tc.status, rr.Body.String())
			}
			if tc.status == http.StatusRequestEntityTooLarge {
				if proxied {
					t.Fatal("oversized request reached the backend")
				}
				if !strings.Contains(rr.Body.String(), "request_too_large") {
					t.Fatalf("body=%s, want request_too_large error code", rr.Body.String())
				}
			}
		})
	}
}

func TestUnknownModelReturnsOpenAI404(t *testing.T) {
	h := testHandler(t, "http://example.local:8000", "", 0)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"unknown"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "model_not_found") {
		t.Fatalf("unexpected response: %d %s", rr.Code, rr.Body.String())
	}
}

func TestRequestLoggingCapturesRootNotFound(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	h := testHandlerWithRequestLog(t, "http://example.local:8000", "", 0, RequestLogOptions{Enabled: true}, logger)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	entry := singleLogEntry(t, logs.String())
	if entry["msg"] != "http request completed" || entry["path"] != "/" || int(entry["status"].(float64)) != http.StatusNotFound {
		t.Fatalf("unexpected log entry: %#v", entry)
	}
	if _, ok := entry["request_body"]; ok {
		t.Fatalf("body was logged when body logging is disabled: %#v", entry)
	}
}

func TestRequestLoggingCapturesBodiesAndRedactsSensitiveHeaders(t *testing.T) {
	var upstreamBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		upstreamBody = string(body)
		w.Header().Set("Set-Cookie", "session=secret")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	h := testHandlerWithRequestLog(t, upstream.URL, "secret", 0, RequestLogOptions{Enabled: true, IncludeBody: true, MaxBodyBytes: 1024}, logger)

	body := `{"model":"m","input":"hello"}`
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Api-Key", "secret-api-key")
	req.Header.Set("X-Provider-Api_Key", "secret-provider-key")
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if upstreamBody != body {
		t.Fatalf("request body was not preserved: got %q want %q", upstreamBody, body)
	}

	entry := singleLogEntry(t, logs.String())
	if entry["request_body"] != body || entry["response_body"] != `{"ok":true}` {
		t.Fatalf("unexpected logged bodies: %#v", entry)
	}
	requestHeaders := entry["request_headers"].(map[string]any)
	if got := requestHeaders["Authorization"].([]any)[0]; got != "[REDACTED]" {
		t.Fatalf("authorization header was not redacted: %#v", requestHeaders)
	}
	if got := requestHeaders["Cookie"].([]any)[0]; got != "[REDACTED]" {
		t.Fatalf("cookie header was not redacted: %#v", requestHeaders)
	}
	if got := requestHeaders["Api-Key"].([]any)[0]; got != "[REDACTED]" {
		t.Fatalf("api-key header was not redacted: %#v", requestHeaders)
	}
	if got := requestHeaders["X-Provider-Api_key"].([]any)[0]; got != "[REDACTED]" {
		t.Fatalf("api_key variant header was not redacted: %#v", requestHeaders)
	}
	responseHeaders := entry["response_headers"].(map[string]any)
	if got := responseHeaders["Set-Cookie"].([]any)[0]; got != "[REDACTED]" {
		t.Fatalf("set-cookie header was not redacted: %#v", responseHeaders)
	}
}

func TestRequestLoggingCanIncludeSensitiveHeadersForAuthDebugging(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	h := testHandlerWithRequestLog(t, "http://example.local:8000", "secret", 0, RequestLogOptions{Enabled: true, IncludeBody: true, IncludeSensitiveHeaders: true, MaxBodyBytes: 1024}, logger)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer wrong-token")
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	entry := singleLogEntry(t, logs.String())
	requestHeaders := entry["request_headers"].(map[string]any)
	if got := requestHeaders["Authorization"].([]any)[0]; got != "Bearer wrong-token" {
		t.Fatalf("authorization header was not logged for debugging: %#v", requestHeaders)
	}
}

func TestVoiceRegistryRoutesByQueryModel(t *testing.T) {
	var gotMethod, gotPath, gotModel, gotOther string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotModel, gotOther = r.URL.Query().Get("model"), r.URL.Query().Get("names_only")
		_, _ = w.Write([]byte(`{"voices":["default","ntfy"]}`))
	}))
	defer upstream.Close()
	h := aliasTestHandler(t, upstream.URL)
	for _, tc := range []struct{ method, target, wantPath, wantModel string }{
		{"GET", "/v1/audio/voices?model=openai/gpt-5&names_only=true", "/v1/audio/voices", "canonical-model"},
		{"GET", "/v1/audio/voices?model=canonical-model&names_only=true", "/v1/audio/voices", "canonical-model"},
		{"DELETE", "/v1/audio/voices/narrator?model=tambo/openai/gpt-5&names_only=true", "/v1/audio/voices/narrator", "canonical-model"},
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.target, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s: status=%d body=%s", tc.method, tc.target, rr.Code, rr.Body.String())
		}
		if gotMethod != tc.method || gotPath != tc.wantPath || gotModel != tc.wantModel || gotOther != "true" {
			t.Fatalf("%s %s forwarded as %s %s model=%q names_only=%q", tc.method, tc.target, gotMethod, gotPath, gotModel, gotOther)
		}
	}
	// Only the model value changes; the rest of the raw query is untouched.
	var gotRaw string
	raw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotRaw = r.URL.RawQuery }))
	defer raw.Close()
	rr := httptest.NewRecorder()
	aliasTestHandler(t, raw.URL).ServeHTTP(rr, httptest.NewRequest("GET", "/v1/audio/voices?names_only=%74rue&model=openai%2Fgpt-5&x=a+b%2Fc", nil))
	if want := "names_only=%74rue&model=canonical-model&x=a+b%2Fc"; rr.Code != http.StatusOK || gotRaw != want {
		t.Fatalf("status=%d raw query %q, want %q", rr.Code, gotRaw, want)
	}
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/audio/voices?model=unknown", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown query model: %d", rr.Code)
	}
	// Elsewhere the query parameter is not a model location.
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/audio/speech?model=canonical-model", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("query model outside the voice registry: %d", rr.Code)
	}
}

func TestVoiceUploadIsReplayedByteForByteOnRetry(t *testing.T) {
	var bodies []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if len(bodies) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	h := testHandler(t, upstream.URL, "", 1)
	sent := "--b\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\nnarrator\r\n--b\r\nContent-Disposition: form-data; name=\"audio_sample\"; filename=\"ref.wav\"\r\n\r\n" + strings.Repeat("\x01", 4096) + "\r\n--b--\r\n"
	req := httptest.NewRequest("POST", "/v1/audio/voices?model=m", strings.NewReader(sent))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if len(bodies) != 2 || bodies[0] != sent || bodies[1] != sent {
		t.Fatalf("got %d attempts; bodies identical to the upload: %v", len(bodies), len(bodies) == 2 && bodies[0] == sent && bodies[1] == sent)
	}
}

func TestMissingModelReturnsOpenAI400(t *testing.T) {
	h := testHandler(t, "http://example.local:8000", "", 0)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"input":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "model_missing") {
		t.Fatalf("unexpected response: %d %s", rr.Code, rr.Body.String())
	}
}

func TestUpstreamUnavailableReturnsOpenAIErrorWithRouteInfo(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	h := testHandler(t, "http://"+addr, "", 0)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "upstream_unavailable") || !strings.Contains(rr.Body.String(), `"model":"m"`) {
		t.Fatalf("unexpected response: %d %s", rr.Code, rr.Body.String())
	}
	// Container names and backend addresses stay in the server log.
	if strings.Contains(rr.Body.String(), "container-m") || strings.Contains(rr.Body.String(), addr) {
		t.Fatalf("response leaks route internals: %s", rr.Body.String())
	}
}

func TestBackendUnsupportedEndpointPassesThroughUnchanged(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", "yes")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`backend says no`))
	}))
	defer upstream.Close()
	h := testHandler(t, upstream.URL, "", 0)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/not-a-real-openai-endpoint", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusTeapot || rr.Header().Get("X-Backend") != "yes" || rr.Body.String() != "backend says no" {
		t.Fatalf("upstream response not passed through: %d headers=%v body=%q", rr.Code, rr.Header(), rr.Body.String())
	}
}

func TestRouteDropsConfiguredHeadersAndJSONPaths(t *testing.T) {
	var upstreamHeaders http.Header
	var upstreamBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHeaders = r.Header.Clone()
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
		DropHeaders: []string{"X-Secret", "X-Not-Present"},
		DropJSON:    []string{"metadata.secret", "messages[*].internal", "items[1]", `$["dotted.key"].secret`, "absent.path"},
	}}, Conflicts: map[string]Conflict{}})
	h := Handler{Store: store, Proxy: proxy.New(2*time.Second, 0, 0, nil)}.Routes()

	body := `{"model":"m","metadata":{"secret":"drop","keep":"yes"},"messages":[{"content":"one","internal":1},{"content":"two"}],"items":["zero","one","two"],"dotted.key":{"secret":true,"keep":true}}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Secret", "remove me")
	req.Header.Set("X-Keep", "keep me")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if upstreamHeaders.Get("X-Secret") != "" || upstreamHeaders.Get("X-Keep") != "keep me" {
		t.Fatalf("unexpected upstream headers: %#v", upstreamHeaders)
	}
	var got map[string]any
	if err := json.Unmarshal(upstreamBody, &got); err != nil {
		t.Fatalf("invalid upstream JSON %q: %v", upstreamBody, err)
	}
	metadata := got["metadata"].(map[string]any)
	if _, ok := metadata["secret"]; ok || metadata["keep"] != "yes" {
		t.Fatalf("metadata was not filtered correctly: %#v", metadata)
	}
	messages := got["messages"].([]any)
	if _, ok := messages[0].(map[string]any)["internal"]; ok {
		t.Fatalf("wildcard path was not dropped: %#v", messages)
	}
	items := got["items"].([]any)
	if len(items) != 2 || items[0] != "zero" || items[1] != "two" {
		t.Fatalf("array item was not dropped: %#v", items)
	}
	dotted := got["dotted.key"].(map[string]any)
	if _, ok := dotted["secret"]; ok || dotted["keep"] != true {
		t.Fatalf("bracket property was not filtered correctly: %#v", dotted)
	}
}

func TestBinaryAudioResponseProxied(t *testing.T) {
	payload := []byte{0x00, 0x11, 0xff, 0x22}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()
	h := testHandler(t, upstream.URL, "", 0)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/audio/speech", strings.NewReader(`{"model":"m","input":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "audio/mpeg" || !bytes.Equal(rr.Body.Bytes(), payload) {
		t.Fatalf("binary response mismatch: %d %q %v", rr.Code, rr.Header().Get("Content-Type"), rr.Body.Bytes())
	}
}

func TestStreamingResponseIsProxiedWithoutWaitingForWholeBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: first\n\n"))
		flusher.Flush()
		time.Sleep(250 * time.Millisecond)
		_, _ = w.Write([]byte("data: second\n\n"))
	}))
	defer upstream.Close()

	tambo := httptest.NewServer(testHandler(t, upstream.URL, "", 0))
	defer tambo.Close()
	start := time.Now()
	resp, err := http.Post(tambo.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "data: first\n\n" {
		t.Fatalf("unexpected first chunk: %q", buf)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("first chunk arrived after full response delay: %s", elapsed)
	}
}

func testHandler(t *testing.T, upstreamURL, token string, retries int) http.Handler {
	t.Helper()
	return testHandlerWithRequestLog(t, upstreamURL, token, retries, RequestLogOptions{}, nil)
}

func testHandlerWithRequestLog(t *testing.T, upstreamURL, token string, retries int, requestLog RequestLogOptions, logger *slog.Logger) http.Handler {
	t.Helper()
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	store.Store(Snapshot{Routes: map[string]Route{"m": {Model: "m", Container: "container-m", URL: parsed, URLString: parsed.String(), Healthy: true}}, Conflicts: map[string]Conflict{}})
	px := proxy.New(2*time.Second, retries, 1*time.Millisecond, nil)
	return Handler{Store: store, Proxy: px, Auth: auth.Middleware{Token: token}, Logger: logger, RequestLog: requestLog}.Routes()
}

func singleLogEntry(t *testing.T, logs string) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("got %d log lines, want 1: %q", len(lines), logs)
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("invalid JSON log line: %v\n%s", err, lines[0])
	}
	return entry
}
