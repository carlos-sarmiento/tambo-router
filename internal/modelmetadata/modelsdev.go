// Package modelmetadata combines backend model cards with best-effort public
// metadata from models.dev.
package modelmetadata

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	ModelsDevURL    = "https://models.dev/api.json"
	publicCacheTTL  = 24 * time.Hour
	backendCacheTTL = 10 * time.Minute
	httpTimeout     = 5 * time.Second
	maxPublicBytes  = 64 << 20
	maxBackendBytes = 8 << 20
	maxBackendPages = 100
	retryBackoff    = 30 * time.Second
)

type backendCacheEntry struct {
	models      map[string]map[string]any
	fetchedAt   time.Time
	lastAttempt time.Time
	lastFailed  bool
}

// Catalog resolves one canonical model against its live backend first, then
// fills fields absent from that response with models.dev metadata.
type Catalog struct {
	Client       *http.Client
	ModelsDevURL string
	Log          *slog.Logger

	mu                sync.Mutex
	public            map[string]map[string]any
	publicFetchedAt   time.Time
	publicLastAttempt time.Time
	publicLastFailed  bool
	publicFlight      chan struct{}
	backends          map[string]backendCacheEntry
	backendFlights    map[string]chan struct{}
}

func New(log *slog.Logger) *Catalog {
	return &Catalog{
		Client: &http.Client{Timeout: httpTimeout}, ModelsDevURL: ModelsDevURL,
		Log: log, backends: map[string]backendCacheEntry{}, backendFlights: map[string]chan struct{}{},
	}
}

// ModelMetadata returns a defensive merged object. It returns nil only when
// neither source has a matching model; source failures are non-fatal.
func (c *Catalog) ModelMetadata(ctx context.Context, backend *url.URL, id string) map[string]any {
	if c == nil || strings.TrimSpace(id) == "" {
		return nil
	}
	var live, public map[string]any
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		live = c.backendModel(ctx, backend, id)
	}()
	go func() {
		defer wg.Done()
		public = c.publicModel(ctx, id)
	}()
	wg.Wait()
	if live == nil {
		return cloneMap(public)
	}
	return mergeMissing(live, public)
}

func (c *Catalog) backendModel(ctx context.Context, backend *url.URL, id string) map[string]any {
	if backend == nil {
		return nil
	}
	key := backend.String()
	for {
		c.mu.Lock()
		cached, ok := c.backends[key]
		if ok && time.Since(cached.fetchedAt) < backendCacheTTL {
			entry := cloneMap(cached.models[id])
			c.mu.Unlock()
			return entry
		}
		if ok && cached.lastFailed && time.Since(cached.lastAttempt) < retryBackoff {
			entry := cloneMap(cached.models[id])
			c.mu.Unlock()
			return entry
		}
		if wait := c.backendFlights[key]; wait != nil {
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return cloneMap(cached.models[id])
			}
		}
		done := make(chan struct{})
		c.backendFlights[key] = done
		c.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), httpTimeout)
		models, err := c.fetchBackend(fetchCtx, backend)
		cancel()
		c.mu.Lock()
		now := time.Now()
		if err == nil {
			cached = backendCacheEntry{models: models, fetchedAt: now, lastAttempt: now}
		} else {
			cached.lastAttempt, cached.lastFailed = now, true
		}
		c.backends[key] = cached
		delete(c.backendFlights, key)
		close(done)
		entry := cloneMap(cached.models[id])
		c.mu.Unlock()
		if err != nil {
			c.warn("backend model metadata refresh failed", "backend", key, "error", err)
		}
		return entry
	}
}

func (c *Catalog) fetchBackend(ctx context.Context, backend *url.URL) (map[string]map[string]any, error) {
	models := map[string]map[string]any{}
	seenCursors := map[string]bool{}
	cursor := ""
	totalBytes := int64(0)
	for page := 0; page < maxBackendPages; page++ {
		u := *backend
		u.Path = strings.TrimRight(u.Path, "/") + "/v1/models"
		u.RawPath, u.RawQuery, u.Fragment = "", "", ""
		if cursor != "" {
			query := u.Query()
			query.Set("after_id", cursor)
			u.RawQuery = query.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.client().Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := readBounded(resp.Body, maxBackendBytes-totalBytes)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		totalBytes += int64(len(body))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("status %d", resp.StatusCode)
		}
		var wrapper struct {
			Data    []map[string]any `json:"data"`
			HasMore bool             `json:"has_more"`
			LastID  string           `json:"last_id"`
		}
		if err := json.Unmarshal(body, &wrapper); err != nil || wrapper.Data == nil {
			var bare []map[string]any
			if err2 := json.Unmarshal(body, &bare); err2 != nil {
				return nil, fmt.Errorf("unrecognized model list shape")
			}
			wrapper.Data = bare
		}
		for _, entry := range wrapper.Data {
			id, _ := entry["id"].(string)
			if id != "" {
				models[id] = cloneMap(entry)
			}
		}
		if !wrapper.HasMore {
			return models, nil
		}
		if wrapper.LastID == "" {
			return nil, fmt.Errorf("paginated model list omitted last_id")
		}
		if seenCursors[wrapper.LastID] {
			return nil, fmt.Errorf("paginated model list repeated cursor %q", wrapper.LastID)
		}
		seenCursors[wrapper.LastID] = true
		cursor = wrapper.LastID
	}
	return nil, fmt.Errorf("model list exceeds %d pages", maxBackendPages)
}

func (c *Catalog) publicModel(ctx context.Context, id string) map[string]any {
	for {
		c.mu.Lock()
		if c.public != nil && time.Since(c.publicFetchedAt) < publicCacheTTL {
			entry := c.public[id]
			c.mu.Unlock()
			return cloneMap(entry)
		}
		if c.publicLastFailed && time.Since(c.publicLastAttempt) < retryBackoff {
			entry := c.public[id]
			c.mu.Unlock()
			return cloneMap(entry)
		}
		if wait := c.publicFlight; wait != nil {
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		done := make(chan struct{})
		c.publicFlight = done
		c.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), httpTimeout)
		catalog, err := c.fetchPublic(fetchCtx)
		cancel()
		c.mu.Lock()
		now := time.Now()
		c.publicLastAttempt = now
		if err == nil {
			c.public, c.publicFetchedAt = catalog, now
			c.publicLastFailed = false
		} else {
			c.publicLastFailed = true
		}
		c.publicFlight = nil
		close(done)
		entry := cloneMap(c.public[id])
		c.mu.Unlock()
		if err != nil {
			c.warn("models.dev metadata refresh failed", "error", err)
		}
		return entry
	}
}

func (c *Catalog) fetchPublic(ctx context.Context) (map[string]map[string]any, error) {
	endpoint := c.ModelsDevURL
	if endpoint == "" {
		endpoint = ModelsDevURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("models.dev returned status %d", resp.StatusCode)
	}
	body, err := readBounded(resp.Body, maxPublicBytes)
	if err != nil {
		return nil, err
	}
	var providers map[string]struct {
		Models map[string]map[string]any `json:"models"`
	}
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, err
	}
	catalog := map[string]map[string]any{}
	add := func(key string, entry map[string]any) {
		if key == "" {
			return
		}
		if previous, ok := catalog[key]; ok {
			catalog[key] = commonMetadata(previous, entry)
			return
		}
		catalog[key] = entry
	}
	for provider, data := range providers {
		for key, entry := range data.Models {
			entry = cloneMap(entry)
			modelID, _ := entry["id"].(string)
			if modelID == "" {
				modelID, entry["id"] = key, key
			}
			add(provider+"/"+key, entry)
			add(key, entry)
			add(modelID, entry)
		}
	}
	return catalog, nil
}

func (c *Catalog) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: httpTimeout}
}

func (c *Catalog) warn(message string, args ...any) {
	if c.Log != nil {
		c.Log.Warn(message, args...)
	}
}

func readBounded(r io.Reader, maximum int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maximum+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maximum {
		return nil, fmt.Errorf("response exceeds %d bytes", maximum)
	}
	return body, nil
}

func mergeMissing(primary, fallback map[string]any) map[string]any {
	out := cloneMap(primary)
	if out == nil {
		out = map[string]any{}
	}
	for key, value := range fallback {
		existing, exists := out[key]
		if !exists {
			out[key] = value
			continue
		}
		a, aOK := existing.(map[string]any)
		b, bOK := value.(map[string]any)
		if aOK && bOK {
			out[key] = mergeMissing(a, b)
		}
	}
	return out
}

func cloneMap(source map[string]any) map[string]any {
	if source == nil {
		return nil
	}
	b, _ := json.Marshal(source)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func commonMetadata(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for key, av := range a {
		bv, ok := b[key]
		if !ok {
			continue
		}
		am, aMap := av.(map[string]any)
		bm, bMap := bv.(map[string]any)
		if aMap && bMap {
			if common := commonMetadata(am, bm); len(common) > 0 {
				out[key] = common
			}
			continue
		}
		ab, _ := json.Marshal(av)
		bb, _ := json.Marshal(bv)
		if string(ab) == string(bb) {
			out[key] = av
		}
	}
	return out
}
