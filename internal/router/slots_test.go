package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/carlos-sarmiento/tambo-router/internal/auth"
	"github.com/carlos-sarmiento/tambo-router/internal/proxy"
	"github.com/carlos-sarmiento/tambo-router/internal/slots"
)

func slotsHandler(t *testing.T, upstreamURL, token string, reporter *slots.Reporter) http.Handler {
	t.Helper()
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	store.Store(Snapshot{Routes: map[string]Route{"m": {Model: "m", Container: "container-m", URL: parsed, URLString: parsed.String(), Healthy: true}}, Conflicts: map[string]Conflict{}})
	px := proxy.New(2*time.Second, 0, time.Millisecond, nil)
	return Handler{Store: store, Proxy: px, Auth: auth.Middleware{Token: token}, Slots: reporter}.Routes()
}

func post(h http.Handler, ctx context.Context, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// The header is on every response: success (counting itself), streams,
// engine errors, auth failures, unknown models; busy returns to 0 after
// errors and cancellations.
func TestSlotsHeaderOnEveryResponseAndCountReturnsToZero(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Test") {
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"boom"}`)
		case "stream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {}\n\n")
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "hang":
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	defer upstream.Close()
	defer close(release)
	rep := slots.NewReporter(5)
	h := slotsHandler(t, upstream.URL, "secret", rep)

	send := func(kind string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("X-Test", kind)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	if rr := send("ok"); rr.Header().Get(slots.Header) != "total=5; busy=1; free=4" {
		t.Fatalf("success: %d %q", rr.Code, rr.Header().Get(slots.Header))
	}
	if rr := send("stream"); rr.Header().Get(slots.Header) != "total=5; busy=1; free=4" || !strings.Contains(rr.Body.String(), "[DONE]") {
		t.Fatalf("stream: %q %q", rr.Header().Get(slots.Header), rr.Body.String())
	}
	if rr := send("error"); rr.Code != 500 || rr.Header().Get(slots.Header) != "total=5; busy=1; free=4" {
		t.Fatalf("engine error: %d %q", rr.Code, rr.Header().Get(slots.Header))
	}
	if rr := post(h, context.Background(), ""); rr.Code != 401 || rr.Header().Get(slots.Header) != "total=5; busy=0; free=5" {
		t.Fatalf("auth failure: %d %q", rr.Code, rr.Header().Get(slots.Header))
	}
	// A cancelled request releases its count.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("X-Test", "hang")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for rep.Counter.Busy() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("hanging request not counted")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if b := rep.Counter.Busy(); b != 0 {
		t.Fatalf("busy after errors and cancel = %d, want 0", b)
	}
}

func TestSlotsEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	rep := slots.NewReporter(5)
	rep.Counter.Begin()
	h := slotsHandler(t, upstream.URL, "secret", rep)
	// Authenticated like the rest of /v1.
	req := httptest.NewRequest("GET", "/v1/slots", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 401 {
		t.Fatalf("unauthenticated slots: %d", rr.Code)
	}
	req.Header.Set("Authorization", "Bearer secret")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var got slots.Stats
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got != (slots.Stats{Total: 5, Busy: 1, Free: 4}) {
		t.Fatalf("slots: %d %s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get(slots.Header) != "total=5; busy=1; free=4" {
		t.Fatalf("slots header %q", rr.Header().Get(slots.Header))
	}
	// The poll itself is not counted.
	if rep.Counter.Busy() != 1 {
		t.Fatal("slots poll counted as engine request")
	}
	// Unknown capacity: 404, no header.
	h = slotsHandler(t, upstream.URL, "secret", slots.NewReporter(0))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 404 || rr.Header().Get(slots.Header) != "" {
		t.Fatalf("unknown capacity: %d %q", rr.Code, rr.Header().Get(slots.Header))
	}
}
