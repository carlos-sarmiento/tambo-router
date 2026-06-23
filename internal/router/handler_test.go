package router

import (
	"bytes"
	"encoding/json"
	"io"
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
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "upstream_unavailable") || !strings.Contains(rr.Body.String(), "container-m") {
		t.Fatalf("unexpected response: %d %s", rr.Code, rr.Body.String())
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
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	store.Store(Snapshot{Routes: map[string]Route{"m": {Model: "m", Container: "container-m", URL: parsed, URLString: parsed.String(), Healthy: true}}, Conflicts: map[string]Conflict{}})
	px := proxy.New(2*time.Second, retries, 1*time.Millisecond, nil)
	return Handler{Store: store, Proxy: px, Auth: auth.Middleware{Token: token}}.Routes()
}
