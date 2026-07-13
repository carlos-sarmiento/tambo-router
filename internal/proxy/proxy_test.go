package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUpstreamRequestUsesDownstreamContext(t *testing.T) {
	upstreamURL, _ := url.Parse("http://backend:8000")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	upstreamReq, err := newUpstreamRequest(req.Context(), req, upstreamURL, 0)
	if err != nil {
		t.Fatal(err)
	}

	cancel()
	select {
	case <-upstreamReq.Context().Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("upstream request context was not canceled with downstream request")
	}
}

func TestDownstreamCancelCancelsInFlightUpstreamRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	entered := make(chan struct{})
	done := make(chan struct{})
	px := New(2*time.Second, 1, 1*time.Millisecond, nil)
	px.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		close(done)
		return nil, r.Context().Err()
	})}

	upstreamURL, _ := url.Parse("http://backend:8000")
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	rr := httptest.NewRecorder()
	serveDone := make(chan struct{})
	go func() {
		px.ServeHTTP(rr, req, Upstream{Model: "m", Container: "backend", URL: upstreamURL, URLString: upstreamURL.String()})
		close(serveDone)
	}()

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("upstream request was not started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("upstream request was not canceled")
	}
	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("proxy did not return after downstream cancellation")
	}
}

func TestUpstreamTimeoutCancelsAttemptWithoutRetry(t *testing.T) {
	var calls atomic.Int32
	px := New(10*time.Millisecond, 1, 1*time.Millisecond, nil)
	px.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}

	upstreamURL, _ := url.Parse("http://backend:8000")
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	rr := httptest.NewRecorder()
	px.ServeHTTP(rr, req, Upstream{Model: "m", Container: "backend", URL: upstreamURL, URLString: upstreamURL.String()})

	if rr.Code != http.StatusGatewayTimeout {
		t.Fatalf("status=%d want=%d body=%s", rr.Code, http.StatusGatewayTimeout, rr.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("deadline-exceeded attempts should not be retried: got %d calls", calls.Load())
	}
}

func TestClientDisconnectAfterHeadersCancelsStreamingUpstream(t *testing.T) {
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("test upstream does not support flushing")
		}
		_, _ = w.Write([]byte("data: first\n\n"))
		flusher.Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	px := New(2*time.Second, 0, 0, nil)
	tambo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		px.ServeHTTP(w, r, Upstream{Model: "m", Container: "backend", URL: upstreamURL, URLString: upstreamURL.String()})
	}))
	defer tambo.Close()

	resp, err := http.Post(tambo.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("data: first\n\n"))
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "data: first\n\n" {
		t.Fatalf("unexpected first chunk: %q", buf)
	}
	_ = resp.Body.Close()

	select {
	case <-upstreamCanceled:
	case <-time.After(time.Second):
		t.Fatal("streaming upstream request was not canceled after downstream client disconnected")
	}
}

func TestBasicRetryOnceOnTransientTransportFailure(t *testing.T) {
	var calls atomic.Int32
	px := New(2*time.Second, 1, 1*time.Millisecond, nil)
	px.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("connection reset by peer")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != `{"model":"m"}` {
			t.Fatalf("unexpected replayed body: %q", body)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`ok`))}, nil
	})}

	upstreamURL, _ := url.Parse("http://backend:8000")
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	body := []byte(`{"model":"m"}`)
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(string(body))), nil }
	rr := httptest.NewRecorder()
	px.ServeHTTP(rr, req, Upstream{Model: "m", Container: "backend", URL: upstreamURL, URLString: upstreamURL.String()})

	if rr.Code != http.StatusOK || rr.Body.String() != "ok" {
		t.Fatalf("unexpected response: %d %q", rr.Code, rr.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls, got %d", calls.Load())
	}
}
