package modelmetadata

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestCatalogMergesLiveBackendOverModelsDevAndCaches(t *testing.T) {
	var backendCalls, publicCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			backendCalls.Add(1)
			if r.URL.Query().Get("after_id") == "" {
				fmt.Fprint(w, `{"data":[{"id":"other"}],"has_more":true,"last_id":"next"}`)
			} else {
				fmt.Fprint(w, `{"data":[{"id":"canonical","limit":{"context":4096},"provider_only":{"nested":"kept"}}]}`)
			}
		case "/catalog":
			publicCalls.Add(1)
			fmt.Fprint(w, `{"test":{"models":{"canonical":{"id":"canonical","reasoning":true,"limit":{"context":1000,"output":128}},"fallback":{"id":"fallback","tool_call":true}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	backend, _ := url.Parse(server.URL)
	catalog := New(nil)
	catalog.Client = server.Client()
	catalog.ModelsDevURL = server.URL + "/catalog"

	for range 2 {
		entry := catalog.ModelMetadata(context.Background(), backend, "canonical")
		if entry["reasoning"] != true || entry["provider_only"].(map[string]any)["nested"] != "kept" {
			t.Fatalf("merged metadata = %#v", entry)
		}
		limit := entry["limit"].(map[string]any)
		if limit["context"] != float64(4096) || limit["output"] != float64(128) {
			t.Fatalf("source precedence = %#v", limit)
		}
	}
	if backendCalls.Load() != 2 || publicCalls.Load() != 1 {
		t.Fatalf("cache misses: backend=%d public=%d", backendCalls.Load(), publicCalls.Load())
	}

	fallback := catalog.ModelMetadata(context.Background(), backend, "fallback")
	if fallback["tool_call"] != true {
		t.Fatalf("public fallback = %#v", fallback)
	}
}

func TestCatalogFailuresBackOffAndReturnNoMetadata(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	backend, _ := url.Parse(server.URL)
	catalog := New(nil)
	catalog.Client = server.Client()
	catalog.ModelsDevURL = server.URL + "/catalog"

	for range 2 {
		if got := catalog.ModelMetadata(context.Background(), backend, "missing"); got != nil {
			t.Fatalf("failed sources returned metadata: %#v", got)
		}
	}
	// One backend request and one public-catalog request; the second lookup is
	// served by the independent negative-cache backoffs.
	if calls.Load() != 2 {
		t.Fatalf("failed sources called %d times, want 2", calls.Load())
	}
}
