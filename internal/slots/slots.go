// Package slots counts requests in flight to the inference engine and
// reports live usage as the X-Tambo-Slots response header and the
// /v1/slots payload. Njia uses the numbers to correct its own per-instance
// busy counts; clients never see the header.
package slots

import (
	"fmt"
	"net/http"
	"sync/atomic"
)

// Header carries live slot usage on every response Tambo sends.
const Header = "X-Tambo-Slots"

// Counter counts requests in flight to the engine. Call Begin when a
// request is accepted for forwarding and End exactly once per Begin,
// typically via defer, when the request finishes.
type Counter struct {
	busy atomic.Int64
}

// Begin marks one request as in flight.
func (c *Counter) Begin() { c.busy.Add(1) }

// End releases one in-flight request.
func (c *Counter) End() { c.busy.Add(-1) }

// Busy returns the current number of in-flight requests.
func (c *Counter) Busy() int64 { return c.busy.Load() }

// Reporter pairs the fixed engine capacity with the busy counter. Total
// is the capacity declared by TAMBO_PARALLEL; zero means the capacity is
// unknown.
type Reporter struct {
	Total   int
	Counter *Counter
}

// NewReporter builds a Reporter for the given engine capacity with a
// fresh counter.
func NewReporter(total int) *Reporter {
	return &Reporter{Total: total, Counter: &Counter{}}
}

// Known reports whether the engine capacity is configured.
func (r *Reporter) Known() bool { return r.Total > 0 }

// Stats is a point-in-time slot reading. Free is clamped at zero so a
// busy count that exceeds the capacity (requests queued for the engine)
// still reports a valid free value.
type Stats struct {
	Total int `json:"total"`
	Busy  int `json:"busy"`
	Free  int `json:"free"`
}

// Stats reads the current usage.
func (r *Reporter) Stats() Stats {
	busy := int(r.Counter.Busy())
	free := r.Total - busy
	if free < 0 {
		free = 0
	}
	return Stats{Total: r.Total, Busy: busy, Free: free}
}

// Format renders the fixed header form total=<n>; busy=<n>; free=<n>.
func (s Stats) Format() string {
	return fmt.Sprintf("total=%d; busy=%d; free=%d", s.Total, s.Busy, s.Free)
}

// Middleware wraps next so every response Tambo sends carries Header,
// read at the moment the response headers are first sent. Requests that
// count themselves via the Reporter's counter (the proxied /v1 path)
// therefore appear as busy in their own response. It replaces any
// backend-supplied Header, so nested Tambo deployments report the outer
// hop's numbers. When the capacity is unknown it passes through
// unchanged so no header is emitted at all.
func (r *Reporter) Middleware(next http.Handler) http.Handler {
	if !r.Known() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		next.ServeHTTP(&responseWriter{ResponseWriter: w, reporter: r}, req)
	})
}

// responseWriter stamps Header on the first WriteHeader or Write so the
// count reflects the instant the headers leave the process.
type responseWriter struct {
	http.ResponseWriter
	reporter *Reporter
	stamped  bool
}

func (rw *responseWriter) stamp() {
	if rw.stamped {
		return
	}
	rw.stamped = true
	rw.Header().Set(Header, rw.reporter.Stats().Format())
}

func (rw *responseWriter) WriteHeader(status int) {
	rw.stamp()
	rw.ResponseWriter.WriteHeader(status)
}

func (rw *responseWriter) Write(p []byte) (int, error) {
	rw.stamp()
	return rw.ResponseWriter.Write(p)
}

// Flush stamps the header before flushing, so a stream that flushes
// before any write still carries it; streaming responses keep working
// through http.Flusher assertions.
func (rw *responseWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		rw.stamp()
		f.Flush()
	}
}

// Unwrap lets http.ResponseController (and friends) reach the wrapped
// writer for Flush and other post-header controls.
func (rw *responseWriter) Unwrap() http.ResponseWriter { return rw.ResponseWriter }
