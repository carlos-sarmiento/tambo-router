package slots

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStatsFormat(t *testing.T) {
	got := (Stats{Total: 5, Busy: 2, Free: 3}).Format()
	want := "total=5; busy=2; free=3"
	if got != want {
		t.Fatalf("Format() = %q, want %q", got, want)
	}
}

func TestStatsClampsFreeAtZero(t *testing.T) {
	r := NewReporter(2)
	for i := 0; i < 3; i++ {
		r.Counter.Begin()
	}
	s := r.Stats()
	if s.Total != 2 || s.Busy != 3 || s.Free != 0 {
		t.Fatalf("Stats() = %+v, want total=2 busy=3 free=0", s)
	}
}

func TestCounterReturnsToZero(t *testing.T) {
	r := NewReporter(4)
	r.Counter.Begin()
	if got := r.Stats(); got.Busy != 1 || got.Free != 3 {
		t.Fatalf("after Begin: %+v", got)
	}
	r.Counter.End()
	if got := r.Stats(); got.Busy != 0 || got.Free != 4 {
		t.Fatalf("after End: %+v", got)
	}
}

func TestMiddlewareHeaderOnFirstWriteHeader(t *testing.T) {
	r := NewReporter(5)
	r.Counter.Begin()
	defer r.Counter.End()
	rec := httptest.NewRecorder()
	handler := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if got := rec.Header().Get(Header); got != "total=5; busy=1; free=4" {
		t.Fatalf("header = %q, want total=5; busy=1; free=4", got)
	}
}

func TestMiddlewareHeaderOnBodyWrite(t *testing.T) {
	r := NewReporter(5)
	rec := httptest.NewRecorder()
	handler := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get(Header); got != "total=5; busy=0; free=5" {
		t.Fatalf("header = %q, want total=5; busy=0; free=5", got)
	}
	if rec.Body.String() != "ok" {
		t.Fatalf("body = %q, want ok", rec.Body.String())
	}
}

func TestMiddlewareReplacesBackendHeader(t *testing.T) {
	r := NewReporter(5)
	rec := httptest.NewRecorder()
	handler := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A nested Tambo's value must be replaced by the outer hop's.
		w.Header().Set(Header, "total=99; busy=99; free=0")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get(Header); got != "total=5; busy=0; free=5" {
		t.Fatalf("header = %q, want the outer reporter's value", got)
	}
}

func TestMiddlewareNoHeaderWhenUnknown(t *testing.T) {
	r := NewReporter(0)
	rec := httptest.NewRecorder()
	handler := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get(Header); got != "" {
		t.Fatalf("header = %q, want absent when capacity is unknown", got)
	}
}

func TestMiddlewareFlushAndResponseController(t *testing.T) {
	r := NewReporter(5)
	r.Counter.Begin()
	defer r.Counter.End()
	rec := httptest.NewRecorder()
	handler := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatalf("wrapped writer does not implement http.Flusher")
		}
		flusher.Flush()
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Fatalf("http.ResponseController Flush: %v", err)
		}
		_, _ = w.Write([]byte("stream"))
	}))
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get(Header); got != "total=5; busy=1; free=4" {
		t.Fatalf("header = %q, want total=5; busy=1; free=4", got)
	}
}
