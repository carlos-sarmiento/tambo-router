package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/carlos-sarmiento/tambo-router/internal/auth"
	"github.com/carlos-sarmiento/tambo-router/internal/openai"
	"github.com/carlos-sarmiento/tambo-router/internal/proxy"
	"github.com/carlos-sarmiento/tambo-router/internal/slots"
)

// DefaultMaxRequestBodyBytes caps /v1 request bodies when Handler.MaxRequestBodyBytes is zero.
const DefaultMaxRequestBodyBytes int64 = 100 << 20

type Handler struct {
	Store         *Store
	Proxy         *proxy.Proxy
	Auth          auth.Middleware
	Logger        *slog.Logger
	RequestLog    RequestLogOptions
	ModelMetadata ModelMetadataSource
	// MaxRequestBodyBytes rejects larger /v1 request bodies with 413. Zero means DefaultMaxRequestBodyBytes.
	MaxRequestBodyBytes int64
	// Slots reports in-flight engine requests: the X-Tambo-Slots header on
	// every response and the /v1/slots payload. It counts every proxied /v1
	// request, whichever route it takes, so it describes one engine only on
	// a Tambo that fronts one engine (see README, TAMBO_PARALLEL). A nil
	// Reporter or unknown
	// capacity (Total 0) disables the header; counting still happens when a
	// Reporter is present.
	Slots *slots.Reporter
}

type ModelMetadataSource interface {
	ModelMetadata(context.Context, *url.URL, string) map[string]any
}

func (h Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", h.handleHealth)
	// The route table names containers, backend URLs and label rules, so it
	// needs the bearer token when one is configured. /health stays open as
	// the liveness probe and reports only counts.
	mux.Handle("GET /health/downstreams", h.Auth.Wrap(http.HandlerFunc(h.handleDownstreams)))
	mux.Handle("/v1/", h.Auth.Wrap(http.HandlerFunc(h.handleV1)))
	handler := h.RequestLog.Wrap(mux, h.log())
	// Outermost so every response, including errors and streams, carries the
	// header; the count is read at the moment headers are first sent.
	if h.Slots != nil {
		handler = h.Slots.Middleware(handler)
	}
	return handler
}

func (h Handler) handleV1(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/slots" {
		h.handleSlots(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		h.handleModels(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		http.NotFound(w, r)
		return
	}

	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, h.maxRequestBodyBytes())
	}
	if model, ok := QueryModel(r); ok {
		h.serveQueryModel(w, r, model)
		return
	}
	model, cleanup, err := ExtractModel(r)
	defer cleanup()
	if r.Body != nil {
		defer r.Body.Close()
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			openai.WriteError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", fmt.Sprintf("Request body exceeds Tambo's %d-byte limit.", tooLarge.Limit), "")
			return
		}
		if errors.Is(err, ErrMissingModel) {
			openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", "model_missing", "Tambo could not determine the target model from this request. Include a top-level JSON model field or multipart form field named model.", "model")
			return
		}
		h.log().Warn("malformed model extraction", "path", r.URL.Path, "error", err)
		openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Tambo could not extract the target model: "+err.Error(), "model")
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
	if route.TargetModel != "" && route.TargetModel != model {
		rewriteCleanup, err := RewriteModel(r, route.TargetModel)
		defer rewriteCleanup()
		if err != nil {
			h.log().Warn("model rewrite failed", "path", r.URL.Path, "model", model, "target_model", route.TargetModel, "error", err)
			openai.WriteError(w, http.StatusInternalServerError, "api_error", "model_rewrite_failed", "Tambo could not rewrite the model alias "+model, "model")
			return
		}
	}
	if err := MapJSONValues(r, route.MapJSON); err != nil {
		h.log().Error("request JSON value mapping failed", "path", r.URL.Path, "model", model, "error", err)
		openai.WriteError(w, http.StatusInternalServerError, "api_error", "request_map_failed", "Tambo could not apply the configured JSON value mappings", "body")
		return
	}
	if err := DropJSONPaths(r, route.DropJSON); err != nil {
		h.log().Error("request JSON filtering failed", "path", r.URL.Path, "model", model, "error", err)
		openai.WriteError(w, http.StatusInternalServerError, "api_error", "request_filter_failed", "Tambo could not apply the configured JSON path filters", "body")
		return
	}
	if err := SetJSONValues(r, route.SetJSON); err != nil {
		h.log().Error("request JSON value assignment failed", "path", r.URL.Path, "model", model, "error", err)
		openai.WriteError(w, http.StatusInternalServerError, "api_error", "request_set_failed", "Tambo could not apply the configured JSON value assignments", "body")
		return
	}
	forwarded := model
	if route.TargetModel != "" {
		forwarded = route.TargetModel
	}
	if h.Slots != nil {
		// Count the request from the moment it is accepted for forwarding.
		// Retries inside the proxy keep this single count; the deferred End
		// runs exactly once when ServeHTTP returns.
		h.Slots.Counter.Begin()
		defer h.Slots.Counter.End()
	}
	h.Proxy.ServeHTTP(w, r, proxy.Upstream{
		Model: route.Model, Container: route.Container, URL: route.URL, URLString: route.URLString,
		DropHeaders: route.DropHeaders, ForwardedModel: forwarded,
	})
}

func (h Handler) handleSlots(w http.ResponseWriter, _ *http.Request) {
	if h.Slots == nil || !h.Slots.Known() {
		// Unknown capacity: the endpoint exists but cannot answer. Njia keeps
		// its own count in that case.
		openai.WriteError(w, http.StatusNotFound, "invalid_request_error", "slots_unconfigured", "TAMBO_PARALLEL is not set, so this Tambo does not report engine slot usage", "slots")
		return
	}
	writeJSON(w, http.StatusOK, h.Slots.Stats())
}

func (h Handler) handleModels(w http.ResponseWriter, r *http.Request) {
	models := h.Store.Models()
	data := make([]map[string]any, len(models))
	var wg sync.WaitGroup
	for i, route := range models {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var entry map[string]any
			if h.ModelMetadata != nil {
				entry = h.ModelMetadata.ModelMetadata(r.Context(), route.URL, route.TargetModel)
			}
			if entry == nil {
				entry = map[string]any{}
			}
			applyModelType(entry, route)
			entry["id"] = route.Model
			if _, ok := entry["object"]; !ok {
				entry["object"] = "model"
			}
			if _, ok := entry["created"]; !ok {
				entry["created"] = int64(0)
			}
			if _, ok := entry["owned_by"]; !ok {
				entry["owned_by"] = "docker:" + route.Container
			}
			data[i] = entry
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (h Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	snapshot := h.Store.Snapshot()
	status := "ok"
	if len(snapshot.Conflicts) > 0 || len(snapshot.Warnings) > 0 {
		status = "degraded"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       status,
		"models":       len(snapshot.Routes),
		"conflicts":    len(snapshot.Conflicts),
		"generated_at": snapshot.GeneratedAt,
	})
}

func (h Handler) handleDownstreams(w http.ResponseWriter, _ *http.Request) {
	snapshot := h.Store.Snapshot()
	routes := make([]Route, 0, len(snapshot.Routes))
	for _, route := range snapshot.Routes {
		routes = append(routes, route)
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Model < routes[j].Model })

	conflicts := make([]Conflict, 0, len(snapshot.Conflicts))
	for _, conflict := range snapshot.Conflicts {
		conflicts = append(conflicts, conflict)
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].Model < conflicts[j].Model })

	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at": snapshot.GeneratedAt,
		"routes":       routes,
		"conflicts":    conflicts,
		"warnings":     snapshot.Warnings,
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (h Handler) maxRequestBodyBytes() int64 {
	if h.MaxRequestBodyBytes > 0 {
		return h.MaxRequestBodyBytes
	}
	return DefaultMaxRequestBodyBytes
}

func (h Handler) log() *slog.Logger {
	if h.Logger != nil {
		return h.Logger
	}
	return slog.Default()
}
