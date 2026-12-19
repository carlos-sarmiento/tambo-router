package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/carlos-sarmiento/tambo-router/internal/openai"
)

type Upstream struct {
	Model       string
	Container   string
	URL         *url.URL
	URLString   string
	DropHeaders []string
	// ForwardedModel is the model the request was forwarded with, after
	// any alias rewrite. It answers ModelHeader when the backend does not.
	ForwardedModel string
}

// ModelHeader reports the model that served a request. Only the deepest hop
// that knows it sets the header; every proxy above passes it through, so a
// backend's own value always wins over the forwarded model.
const ModelHeader = "X-Njia-Model"

type Proxy struct {
	Client          *http.Client
	Retries         int
	RetryBackoff    time.Duration
	UpstreamTimeout time.Duration
	Logger          *slog.Logger
	// TrustedProxies lists the peers whose X-Forwarded-For and related
	// forwarding headers are kept and extended. A request from any other
	// peer has those headers replaced: X-Forwarded-For becomes just the
	// peer's address, so a client cannot spoof its origin to the backend.
	TrustedProxies []netip.Prefix
}

func New(timeout time.Duration, retries int, backoff time.Duration, logger *slog.Logger) *Proxy {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	return &Proxy{
		Client:          &http.Client{Transport: transport},
		Retries:         retries,
		RetryBackoff:    backoff,
		UpstreamTimeout: timeout,
		Logger:          logger,
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request, route Upstream) {
	if route.URL == nil {
		p.log().Error("route has no upstream URL", "model", route.Model, "container", route.Container)
		openai.WriteError(w, http.StatusServiceUnavailable, "upstream_unavailable", "upstream_unavailable", "Upstream backend for model "+route.Model+" is unavailable", "model")
		return
	}
	attempts := p.Retries + 1
	if attempts < 1 {
		attempts = 1
	}

	var lastErr error
	var lastStatus int
	for attempt := 0; attempt < attempts; attempt++ {
		if r.Context().Err() != nil {
			return
		}
		if attempt > 0 {
			p.log().Warn("retrying upstream request", "model", route.Model, "container", route.Container, "attempt", attempt+1, "max_attempts", attempts, "last_error", errString(lastErr), "last_status", lastStatus)
			if p.RetryBackoff > 0 {
				timer := time.NewTimer(p.RetryBackoff)
				select {
				case <-timer.C:
				case <-r.Context().Done():
					timer.Stop()
					return
				}
			}
		}

		attemptCtx, cancelAttempt := p.attemptContext(r.Context())
		upstreamReq, err := p.newUpstreamRequest(attemptCtx, r, route.URL, attempt)
		if err != nil {
			cancelAttempt()
			p.log().Error("building upstream request failed", "model", route.Model, "container", route.Container, "url", route.URLString, "attempt", attempt+1, "error", err)
			openai.WriteUpstreamError(w, http.StatusBadGateway, route.Model, "request could not be forwarded")
			return
		}
		dropRequestHeaders(upstreamReq, route.DropHeaders)
		resp, err := p.Client.Do(upstreamReq)
		if err != nil {
			cancelAttempt()
			if r.Context().Err() != nil {
				return
			}
			lastErr = err
			if attempt+1 < attempts && retryableTransportError(err) {
				continue
			}
			p.log().Warn("upstream transport failure", "model", route.Model, "container", route.Container, "url", route.URLString, "error", err)
			status, reason := http.StatusBadGateway, "connection failed"
			if errors.Is(err, context.DeadlineExceeded) {
				status, reason = http.StatusGatewayTimeout, "timed out"
			}
			openai.WriteUpstreamError(w, status, route.Model, reason)
			return
		}

		if attempt+1 < attempts && retryableStatus(resp.StatusCode) {
			lastStatus = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			cancelAttempt()
			continue
		}

		copyResponse(w, resp, route.ForwardedModel)
		cancelAttempt()
		return
	}

	// Unreachable while the loop always returns on its final attempt; kept
	// so a future change to the loop cannot fall through without a response.
	p.log().Warn("upstream retries exhausted", "model", route.Model, "container", route.Container, "url", route.URLString, "last_error", errString(lastErr), "last_status", lastStatus)
	openai.WriteUpstreamError(w, http.StatusBadGateway, route.Model, fmt.Sprintf("retries exhausted (last status %d)", lastStatus))
}

func (p *Proxy) attemptContext(parent context.Context) (context.Context, context.CancelFunc) {
	if p.UpstreamTimeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, p.UpstreamTimeout)
}

func (p *Proxy) newUpstreamRequest(ctx context.Context, original *http.Request, base *url.URL, attempt int) (*http.Request, error) {
	upstreamURL := *base
	upstreamURL.Path = singleJoiningSlash(base.Path, original.URL.Path)
	upstreamURL.RawPath = ""
	upstreamURL.RawQuery = original.URL.RawQuery

	var body io.ReadCloser
	var err error
	if attempt == 0 {
		body = original.Body
	} else if original.GetBody != nil {
		body, err = original.GetBody()
		if err != nil {
			return nil, err
		}
	} else {
		return nil, errors.New("request body is not replayable")
	}

	req, err := http.NewRequestWithContext(ctx, original.Method, upstreamURL.String(), body)
	if err != nil {
		if body != nil {
			_ = body.Close()
		}
		return nil, err
	}
	req.ContentLength = original.ContentLength
	req.Header = cloneHeaderWithoutHopByHop(original.Header)
	req.Host = base.Host
	p.setForwardedFor(req.Header, original.RemoteAddr)
	return req, nil
}

func copyResponse(w http.ResponseWriter, resp *http.Response, forwardedModel string) {
	defer resp.Body.Close()
	copyHeaderWithoutHopByHop(w.Header(), resp.Header)
	if resp.Header.Get(ModelHeader) == "" && headerSafe(forwardedModel) {
		w.Header().Set(ModelHeader, forwardedModel)
	}
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			flusher.Flush()
		}
		if readErr != nil {
			return
		}
	}
}

func cloneHeaderWithoutHopByHop(src http.Header) http.Header {
	dst := make(http.Header, len(src))
	copyHeaderWithoutHopByHop(dst, src)
	return dst
}

func copyHeaderWithoutHopByHop(dst, src http.Header) {
	for _, h := range hopHeaders(src) {
		dst.Del(h)
	}
	for key, values := range src {
		if isHopByHop(key) {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func hopHeaders(h http.Header) []string {
	values := h.Values("Connection")
	var headers []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				headers = append(headers, trimmed)
			}
		}
	}
	return headers
}

func isHopByHop(key string) bool {
	switch strings.ToLower(key) {
	case "connection", "proxy-connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

// clientForwardingHeaders are the headers a proxy uses to describe the
// original client. They are only believed when a trusted proxy sent them.
var clientForwardingHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Forwarded-Server", "X-Real-Ip"}

// setForwardedFor appends the peer to X-Forwarded-For when the peer is a
// trusted proxy. Otherwise Tambo is the edge: the client's own forwarding
// headers are discarded and X-Forwarded-For names only the peer.
func (p *Proxy) setForwardedFor(header http.Header, remoteAddr string) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	if !p.trustedPeer(host) {
		for _, h := range clientForwardingHeaders {
			header.Del(h)
		}
	}
	if host == "" {
		return
	}
	// Join every prior value: a proxy may send the chain as several header lines.
	prior := strings.Join(header.Values("X-Forwarded-For"), ", ")
	if prior == "" {
		header.Set("X-Forwarded-For", host)
	} else {
		header.Set("X-Forwarded-For", prior+", "+host)
	}
}

func (p *Proxy) trustedPeer(host string) bool {
	if len(p.TrustedProxies) == 0 || host == "" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range p.TrustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func dropRequestHeaders(r *http.Request, headers []string) {
	for _, header := range headers {
		r.Header.Del(header)
		switch {
		case strings.EqualFold(header, "User-Agent"):
			// An explicitly empty User-Agent prevents net/http from adding its default.
			r.Header["User-Agent"] = []string{""}
		case strings.EqualFold(header, "Content-Length"):
			// Content-Length is represented by a Request field, not only Header.
			r.ContentLength = -1
		}
	}
}

func retryableTransportError(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func retryableStatus(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	default:
		return a + b
	}
}

func (p *Proxy) log() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// headerSafe rejects a value that is empty or not printable ASCII, so the
// header is omitted rather than carrying a mangled model name.
func headerSafe(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return false
		}
	}
	return true
}
