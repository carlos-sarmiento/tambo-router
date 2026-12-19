package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
	upstreamReq, err := (&Proxy{}).newUpstreamRequest(req.Context(), req, upstreamURL, 0)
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

func TestForwardedForTrustsOnlyConfiguredProxies(t *testing.T) {
	upstreamURL, _ := url.Parse("http://backend:8000")
	trusted := []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}
	for _, tc := range []struct {
		name        string
		trusted     []netip.Prefix
		remote      string
		xff         []string
		wantXFF     string
		wantFwdKept bool
	}{
		{name: "edge drops client chain", remote: "203.0.113.9:5555", xff: []string{"1.2.3.4"}, wantXFF: "203.0.113.9"},
		{name: "edge without client chain", remote: "203.0.113.9:5555", wantXFF: "203.0.113.9"},
		{name: "untrusted peer drops chain", trusted: trusted, remote: "10.1.2.3:5555", xff: []string{"1.2.3.4"}, wantXFF: "10.1.2.3"},
		{name: "trusted peer extends chain", trusted: trusted, remote: "10.20.0.5:5555", xff: []string{"1.2.3.4", "5.6.7.8"}, wantXFF: "1.2.3.4, 5.6.7.8, 10.20.0.5", wantFwdKept: true},
		{name: "trusted peer without chain", trusted: trusted, remote: "10.20.0.5:5555", wantXFF: "10.20.0.5", wantFwdKept: true},
		{name: "mapped IPv4 peer is trusted", trusted: trusted, remote: "[::ffff:10.20.0.5]:5555", xff: []string{"1.2.3.4"}, wantXFF: "1.2.3.4, ::ffff:10.20.0.5", wantFwdKept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/v1/models", nil)
			req.RemoteAddr = tc.remote
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("X-Real-Ip", "1.2.3.4")
			p := &Proxy{TrustedProxies: tc.trusted}
			up, err := p.newUpstreamRequest(context.Background(), req, upstreamURL, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(up.Header.Values("X-Forwarded-For"), "|"); got != tc.wantXFF {
				t.Fatalf("X-Forwarded-For = %q, want %q", got, tc.wantXFF)
			}
			kept := up.Header.Get("X-Forwarded-Proto") == "https" && up.Header.Get("X-Real-Ip") == "1.2.3.4"
			if kept != tc.wantFwdKept {
				t.Fatalf("forwarding headers kept=%v, want %v: %v", kept, tc.wantFwdKept, up.Header)
			}
		})
	}
}

func TestUpstreamErrorsHideInternalDetails(t *testing.T) {
	px := New(2*time.Second, 0, time.Millisecond, nil)
	px.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp 10.21.0.4:8000: connect: connection refused")
	})}
	upstreamURL, _ := url.Parse("http://secret-container:8000")
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`))
	rr := httptest.NewRecorder()
	px.ServeHTTP(rr, req, Upstream{Model: "m", Container: "secret-container", URL: upstreamURL, URLString: upstreamURL.String()})
	body := rr.Body.String()
	if rr.Code != http.StatusBadGateway || !strings.Contains(body, "upstream_unavailable") || !strings.Contains(body, "connection failed") {
		t.Fatalf("unexpected response: %d %s", rr.Code, body)
	}
	for _, leak := range []string{"secret-container", "10.21.0.4", "8000", "dial tcp"} {
		if strings.Contains(body, leak) {
			t.Fatalf("response leaks %q: %s", leak, body)
		}
	}
}
