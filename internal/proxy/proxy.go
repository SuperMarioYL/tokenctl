// Package proxy is the runtime that fronts inbound LLM traffic, attributes
// every streamed token to a leaf in the budget tree, and exposes Prometheus
// metrics + a /v1/snapshot endpoint that powers `tokenctl top`.
//
// The package owns two HTTP servers:
//
//   - the proxy listener (cfg.Listen) handles client traffic. Each request is
//     matched against a registered providers.Provider, admitted via the
//     budget tree, then forwarded to the upstream LLM API with the response
//     body wrapped in a meter that parses SSE events (or buffered JSON) for
//     token usage and reports deltas back to the admission ticket.
//
//   - the metrics listener (cfg.Metrics.Listen) serves Prometheus on
//     cfg.Metrics.Path and the snapshot endpoint `/v1/snapshot` consumed by
//     the `tokenctl top` CLI.
//
// The budget tree is supplied by the caller as a Tree. The proxy makes no
// scheduling decisions itself; it only enforces what Tree.Admit returns.
// m1 ships the metering + endpoints; m2 wires throttle / 429 deny; m3 wires
// in-flight preemption via Admission.Release on context cancellation.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/SuperMarioYL/tokenctl/internal/config"
	"github.com/SuperMarioYL/tokenctl/internal/providers"
)

// Tree is the contract the proxy needs from the runtime budget tree.
//
// Admit pins an inbound api key + provider + parsed model to a leaf and returns
// an Admission ticket the proxy uses for the lifetime of the request. The
// model (the parsed request `model` field, e.g. "claude-opus-4-") drives the
// model_tiers sub-ceiling / cost_multiplier (feat_model_tier_override); pass
// "" when no model is recoverable. The returned errors drive the proxy's HTTP
// response: ErrUnknownKey -> 401, ErrThrottled -> Retry-After 429 (m2),
// ErrDenied -> 429 with X-TokenCtl-Reason: budget_exceeded (m2, or
// budget_exceeded_tier for a model-tier cap). Snapshot returns whatever
// JSON-serialisable view powers `tokenctl top`; the proxy does not interpret
// its shape.
type Tree interface {
	Admit(apiKey, provider, model string) (Admission, error)
	Snapshot() any

	// GroupForKey resolves an inbound api key to the dotted leaf path it is
	// bound to, or "" when no leaf claims it. Admit cannot supply this on the
	// error path (it returns no ticket there), but the admission contract
	// documents the leaf path in X-TokenCtl-Group on a deny, so the proxy needs
	// a way to label a rejection with the bucket it belonged to
	// (fix-deny-response-missing-group-header).
	GroupForKey(apiKey string) string
}

// Admission is the per-request ticket Tree.Admit issues.
//
// GroupPath is the dotted tree path (e.g. "acme.team-platform.alice") used
// as a label on per-request metrics. AddInput / AddOutput report token
// deltas as the upstream response streams in; the implementation MUST be
// safe to call from the same goroutine that owns the response body reader.
// Release returns the in-flight slot to the tree and is called exactly once
// per ticket via defer.
type Admission interface {
	GroupPath() string
	AddInput(n int64)
	AddOutput(n int64)
	Release()

	// Context is cancelled when the arbiter preempts this request (or when
	// Release is called). The proxy injects it into the upstream call so a
	// preempt actually tears down the in-flight upstream stream
	// (fix-preemption-not-wired-to-upstream).
	Context() context.Context

	// Preempted reports whether the arbiter cancelled this admission, so the
	// proxy can distinguish a deliberate preempt from a client/upstream
	// disconnect and emit 499 + X-TokenCtl-Reason: preempted_by_sibling.
	Preempted() bool
}

// Store is the optional persistence layer. m1 doesn't require any methods;
// m3 will add an audit-log append point. Accepting it as a typed parameter
// today means main.go's signature stays stable across milestones.
type Store interface{}

// Tree.Admit error sentinels. The proxy package owns these so the budget
// package can return them by value without an import cycle.
var (
	// ErrUnknownKey signals an inbound credential is not bound to any leaf.
	ErrUnknownKey = errors.New("tokenctl: api key not bound to a tree leaf")

	// ErrThrottled signals a soft-throttle: the leaf is past its soft
	// threshold and the request should be delayed (m2 will queue, m1 simply
	// 429s).
	ErrThrottled = errors.New("tokenctl: leaf is soft-throttled")

	// ErrDenied signals a hard deny: the leaf is over its budget. The proxy
	// emits 429 with X-TokenCtl-Reason: budget_exceeded and the leaf path in
	// X-TokenCtl-Group.
	ErrDenied = errors.New("tokenctl: budget exceeded")

	// ErrTierDenied signals a hard deny at a model-tier sub-ceiling
	// (feat_model_tier_override): it wraps ErrDenied so the proxy's 429 path
	// still fires, but the reason header is budget_exceeded_tier. The budget
	// package returns it when a tier's windowed counter crosses its own
	// ceiling independently of the node's flat budget.
	ErrTierDenied = fmt.Errorf("tokenctl: tier budget exceeded: %w", ErrDenied)
)

// statusClientClosedRequest is nginx's non-standard 499 "Client Closed
// Request". The proxy returns it to the client when the arbiter preempts an
// in-flight request, mirroring the m3 contract
// (fix-preemption-not-wired-to-upstream).
const statusClientClosedRequest = 499

// errPreempted is returned from ModifyResponse to route a preempted-but-already
// -responded upstream call into ErrorHandler so it emits 499 before any client
// bytes are written.
var errPreempted = errors.New("tokenctl: preempted")

// errMidStreamPreempt is returned from the SSE metered reader when the arbiter
// preempts AFTER response headers have already been flushed to the client. The
// 200 status line can no longer be rewritten to 499, so the mid-stream path
// makes the preemption detectable a different way: it injects a terminating
// SSE `event: error` frame carrying reason=preempted_by_sibling, then returns
// this non-EOF error so httputil.ReverseProxy's copy loop aborts the stream
// non-gracefully (a truncated body ending in an error frame, NOT a clean EOF
// indistinguishable from a normal short completion). A well-behaved SSE client
// that reads to EOF sees the error event before the connection drops.
//
// This is the deferred half of the v0.4.0 preemption contract: pre-header
// preempts still emit 499 (see ModifyResponse/ErrorHandler + statusClient
// ClosedRequest); mid-stream preempts emit the SSE error frame instead.
var errMidStreamPreempt = errors.New("tokenctl: preempted mid-stream")

// midStreamPreemptData is the SSE `data:` payload the mid-stream error frame
// carries. Kept in one place so the reader and its regression test agree on the
// exact contract bytes.
const midStreamPreemptData = `{"reason":"preempted_by_sibling"}`

// midStreamPreemptEvent is the full terminating SSE frame injected into the
// client byte stream when a preempt lands after headers are flushed. It is a
// standalone, self-terminating event (trailing blank line) so it frames
// cleanly even if it is appended right after a partial upstream chunk.
var midStreamPreemptEvent = []byte("event: error\ndata: " + midStreamPreemptData + "\n\n")

// Server holds the runtime state. Construct with New, run with Run.
type Server struct {
	cfg       *config.Config
	store     Store
	tree      Tree
	providers []providers.Provider
	metrics   *metrics
	inFlight  atomic.Int64
	logger    *slog.Logger
}

// New assembles the runtime. It builds provider adapters from cfg.Providers,
// registers prometheus metrics, and (if the tree also implements
// prometheus.Collector) registers the tree's collectors against the same
// registry so /metrics scrapes a single coherent view.
func New(cfg *config.Config, store Store, tree Tree) (*Server, error) {
	if cfg == nil {
		return nil, errors.New("proxy: nil config")
	}
	if tree == nil {
		return nil, errors.New("proxy: nil tree")
	}
	provs := make([]providers.Provider, 0, len(cfg.Providers))
	for _, pc := range cfg.Providers {
		p, err := providers.Build(pc)
		if err != nil {
			return nil, fmt.Errorf("build provider %q: %w", pc.Name, err)
		}
		provs = append(provs, p)
	}
	m := newMetrics()
	if c, ok := tree.(prometheus.Collector); ok {
		m.Registry.MustRegister(c)
	}
	return &Server{
		cfg:       cfg,
		store:     store,
		tree:      tree,
		providers: provs,
		metrics:   m,
		logger:    slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}, nil
}

// Run starts the proxy + metrics listeners and blocks until ctx is cancelled
// or either server fails. A graceful shutdown deadline of 5s is applied on
// teardown so in-flight upstream calls have a chance to drain.
func (s *Server) Run(ctx context.Context) error {
	proxySrv := &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           s.proxyHandler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	metricsSrv := &http.Server{
		Addr:              s.cfg.Metrics.Listen,
		Handler:           s.metricsHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		if s.cfg.TLS.CertFile != "" && s.cfg.TLS.KeyFile != "" {
			errCh <- proxySrv.ListenAndServeTLS(s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
		} else {
			errCh <- proxySrv.ListenAndServe()
		}
	}()
	go func() { errCh <- metricsSrv.ListenAndServe() }()

	var runErr error
	select {
	case <-ctx.Done():
		runErr = ctx.Err()
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = proxySrv.Shutdown(shutdownCtx)
	_ = metricsSrv.Shutdown(shutdownCtx)
	// Drain whichever ListenAndServe returned ErrServerClosed after Shutdown.
	for i := 0; i < 2; i++ {
		select {
		case <-errCh:
		case <-time.After(1 * time.Second):
		}
	}
	return runErr
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

func (s *Server) proxyHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/", s.handleProxy)
	return mux
}

func (s *Server) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(s.cfg.Metrics.Path, promhttp.HandlerFor(s.metrics.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/v1/snapshot", s.handleSnapshot)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// handleSnapshot is consumed by `tokenctl top`. The body is whatever
// Tree.Snapshot returns; clients decode loosely so adding fields is safe.
func (s *Server) handleSnapshot(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(s.tree.Snapshot()); err != nil {
		s.logger.Error("encode snapshot", "err", err)
	}
}

// handleProxy is the hot path: match provider -> identify key -> admit ->
// reverse-proxy with metering.
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	prov := s.matchProvider(r)
	if prov == nil {
		http.Error(w, "no tokenctl provider matches this path", http.StatusNotFound)
		return
	}

	apiKey := prov.APIKeyFromRequest(r)
	if apiKey == "" {
		w.Header().Set("X-TokenCtl-Reason", "missing_api_key")
		http.Error(w, "missing api key (expected Authorization: Bearer ... or x-api-key)", http.StatusUnauthorized)
		return
	}

	// Parse the request model so the budget tree can resolve a model_tiers
	// sub-ceiling / cost_multiplier (feat_model_tier_override). Fail-soft: a
	// model we cannot recover simply gets no tier applied.
	model := prov.ModelFromRequest(r)

	adm, err := s.tree.Admit(apiKey, prov.Name(), model)
	if err != nil {
		s.writeAdmitError(w, err, model, apiKey)
		return
	}
	defer adm.Release()

	groupPath := adm.GroupPath()
	s.inFlight.Add(1)
	s.metrics.InFlightGauge.Inc()
	defer func() {
		s.inFlight.Add(-1)
		s.metrics.InFlightGauge.Dec()
	}()

	started := time.Now()
	s.reverseProxy(prov, adm, w, r)
	s.metrics.DurationSeconds.WithLabelValues(prov.Name(), groupPath).Observe(time.Since(started).Seconds())
	s.metrics.RequestsTotal.WithLabelValues(prov.Name(), groupPath).Inc()
}

func (s *Server) matchProvider(r *http.Request) providers.Provider {
	for _, p := range s.providers {
		if p.Matches(r) {
			return p
		}
	}
	return nil
}

// writeAdmitError translates a Tree.Admit error into the HTTP rejection the
// contract documents. Every branch also stamps X-TokenCtl-Group with the leaf
// the api key is bound to, so a client can tell which bucket a 429 belongs to
// (a leaf deny, an ancestor deny and a wallet deny all surface as
// budget_exceeded) — the same header the preempt path sets. An unbound key
// resolves to "" and therefore carries no group, which is correct: there is no
// bucket to name (fix-deny-response-missing-group-header).
func (s *Server) writeAdmitError(w http.ResponseWriter, err error, model, apiKey string) {
	if group := s.tree.GroupForKey(apiKey); group != "" {
		w.Header().Set("X-TokenCtl-Group", group)
	}
	switch {
	case errors.Is(err, ErrUnknownKey):
		w.Header().Set("X-TokenCtl-Reason", "unknown_key")
		http.Error(w, "api key not bound to any tree leaf — add it to api_keys in tokenctl.yaml", http.StatusUnauthorized)
	case errors.Is(err, ErrTierDenied):
		// Model-tier sub-ceiling hard-deny (feat_model_tier_override): the
		// leaf's parent budget has room, but this tier alone crossed its own
		// ceiling, so sibling Haiku traffic on the same leaf keeps flowing.
		w.Header().Set("X-TokenCtl-Reason", "budget_exceeded_tier")
		if model != "" {
			w.Header().Set("X-TokenCtl-Model", model)
		}
		http.Error(w, "tokenctl: model-tier budget exceeded", http.StatusTooManyRequests)
	case errors.Is(err, ErrThrottled):
		w.Header().Set("X-TokenCtl-Reason", "soft_throttle")
		w.Header().Set("Retry-After", "10")
		http.Error(w, "tokenctl: leaf soft-throttled, retry shortly", http.StatusTooManyRequests)
	case errors.Is(err, ErrDenied):
		w.Header().Set("X-TokenCtl-Reason", "budget_exceeded")
		http.Error(w, "tokenctl: leaf budget exceeded", http.StatusTooManyRequests)
	default:
		s.logger.Error("admit failed", "err", err)
		http.Error(w, "tokenctl: admission failed", http.StatusInternalServerError)
	}
}

// reverseProxy wires httputil.ReverseProxy to the matched upstream with
// FlushInterval=-1 so SSE chunks reach the client immediately, and wraps the
// response body in a SSE-or-JSON metering reader before bytes are copied to
// the client.
func (s *Server) reverseProxy(prov providers.Provider, adm Admission, w http.ResponseWriter, r *http.Request) {
	upstream := prov.Upstream()
	rp := httputil.NewSingleHostReverseProxy(upstream)
	origDirector := rp.Director
	rp.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = upstream.Host
		// Strip hop-by-hop headers that ReverseProxy doesn't already remove.
		req.Header.Del("X-Forwarded-For")
		req.Header.Set("X-Forwarded-Host", req.Host)
	}
	rp.FlushInterval = -1
	rp.ErrorLog = nil

	meter := prov.NewMeter()
	provName := prov.Name()

	rp.ModifyResponse = func(resp *http.Response) error {
		// If the arbiter preempted between dispatch and the upstream response
		// landing, abort here (before any client bytes) so ErrorHandler emits
		// 499 rather than streaming a now-unwanted 200
		// (fix-preemption-not-wired-to-upstream).
		if adm.Preempted() {
			_ = resp.Body.Close()
			return errPreempted
		}
		// Drop content-length when we may rewrap as a streaming reader so the
		// chunked-transfer path takes over cleanly.
		ct := resp.Header.Get("Content-Type")
		switch {
		case isSSE(ct):
			resp.Header.Del("Content-Length")
			sr := newSSEMeteredReader(resp.Body, meter, adm, s.metrics, provName).(*sseMeteredReader)
			// Record which preempt path fired: a mid-stream preempt injects a
			// terminating SSE error frame (this callback) rather than the
			// pre-header 499 emitted upstream in ErrorHandler, so the two branches
			// stay observable (fix-mid-stream-preempt-surfaces-truncated-200-not-
			// 499).
			groupPath := adm.GroupPath()
			sr.onMidStreamPreempt = func() {
				s.metrics.PreemptSignals.WithLabelValues("mid_stream").Inc()
				s.logger.Info("preempt surfaced mid-stream via SSE error frame",
					"group", groupPath, "provider", provName, "reason", "preempted_by_sibling")
			}
			resp.Body = sr
		case isJSON(ct):
			jr := newJSONMeteredReader(resp.Body, meter, adm, s.metrics, provName).(*jsonMeteredReader)
			// Record which preempt path fired: a mid-stream preempt on a
			// non-streamed JSON response aborts the copy non-gracefully here
			// (a truncated body the client fails to parse) rather than the
			// pre-header 499 emitted upstream in ErrorHandler, so the two
			// branches stay observable (fix-json-mid-stream-preempt-not-surfaced).
			groupPath := adm.GroupPath()
			jr.onMidStreamPreempt = func() {
				s.metrics.PreemptSignals.WithLabelValues("mid_stream").Inc()
				s.logger.Info("preempt surfaced mid-stream via JSON body abort",
					"group", groupPath, "provider", provName, "reason", "preempted_by_sibling")
			}
			resp.Body = jr
		}
		// Stamp every upstream response with the leaf we attributed it to —
		// useful for debugging client-side why a particular request landed in
		// a particular bucket.
		resp.Header.Set("X-TokenCtl-Group", adm.GroupPath())
		resp.Header.Set("X-TokenCtl-Provider", provName)
		return nil
	}
	rp.ErrorHandler = func(rw http.ResponseWriter, _ *http.Request, err error) {
		// The arbiter cancels adm.Context() to preempt; that cancellation
		// surfaces here as a context error on the upstream round-trip. Map it
		// to 499 + X-TokenCtl-Reason: preempted_by_sibling so the client sees
		// a deliberate preempt, not a generic 502
		// (fix-preemption-not-wired-to-upstream).
		if adm.Preempted() {
			// Pre-header preempt path: no client bytes were written yet, so the
			// status line can still be set to 499. Recorded under "pre_header" so
			// it's distinguishable from the mid-stream SSE-error-frame path
			// (fix-mid-stream-preempt-surfaces-truncated-200-not-499).
			s.metrics.PreemptSignals.WithLabelValues("pre_header").Inc()
			rw.Header().Set("X-TokenCtl-Reason", "preempted_by_sibling")
			rw.Header().Set("X-TokenCtl-Group", adm.GroupPath())
			rw.Header().Set("X-TokenCtl-Provider", provName)
			http.Error(rw, "tokenctl: request preempted by higher-weight sibling", statusClientClosedRequest)
			return
		}
		s.logger.Error("upstream error", "provider", provName, "err", err)
		rw.Header().Set("X-TokenCtl-Reason", "upstream_error")
		http.Error(rw, "tokenctl: upstream error", http.StatusBadGateway)
	}

	// Inject the admission's cancellable context into the upstream call so an
	// arbiter preempt actually tears the upstream stream down mid-flight
	// instead of letting it run to completion as a silent no-op
	// (fix-preemption-not-wired-to-upstream). We preserve the original request
	// context's values but swap its Done channel for the admission's.
	r = r.WithContext(mergeCancel(r.Context(), adm.Context()))

	rp.ServeHTTP(w, r)
}

// mergeCancel returns a context that carries parent's values but is cancelled
// when EITHER parent or cancel fires. This lets the upstream call honour both
// the client disconnecting (parent) and the arbiter preempting (cancel).
func mergeCancel(parent, cancel context.Context) context.Context {
	ctx, stop := context.WithCancel(parent)
	go func() {
		select {
		case <-cancel.Done():
			stop()
		case <-ctx.Done():
			stop()
		}
	}()
	return ctx
}

func isSSE(contentType string) bool {
	// Take the first MIME segment before any ";" parameter, lower-case it.
	if i := indexByte(contentType, ';'); i >= 0 {
		contentType = contentType[:i]
	}
	return equalFold(contentType, "text/event-stream")
}

func isJSON(contentType string) bool {
	if i := indexByte(contentType, ';'); i >= 0 {
		contentType = contentType[:i]
	}
	return equalFold(contentType, "application/json") || equalFold(contentType, "application/x-ndjson")
}

// Tiny stdlib-free helpers: keep the hot path free of strings.* allocs.

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Metering response-body wrappers
// ---------------------------------------------------------------------------

// sseMeteredReader splits the streamed body into SSE events (separated by
// "\n\n"), feeds event-name + data bytes to the Meter, and forwards the
// untouched bytes to the proxy's copy loop. This is the SSE half of m1.
type sseMeteredReader struct {
	src      io.ReadCloser
	meter    providers.Meter
	adm      Admission
	metrics  *metrics
	provider string

	pending bytes.Buffer
	mu      sync.Mutex

	// streamed latches once at least one byte has been forwarded to the client,
	// i.e. once the 200 status line + headers are irrevocably committed. It is
	// what distinguishes a pre-header preempt (handled as 499 upstream in
	// ModifyResponse/ErrorHandler) from a mid-stream one that must instead be
	// surfaced via the injected SSE error frame.
	streamed atomic.Bool
	// midStreamStarted latches once the terminating error frame has begun
	// emitting so the frame injection happens exactly once even if the arbiter
	// keeps the preempt latched across many Reads.
	midStreamStarted atomic.Bool
	// errFrameLeft holds any bytes of the injected error frame that did not fit
	// in the caller's buffer on the first mid-stream Read; guarded by mu.
	errFrameLeft []byte
	// onMidStreamPreempt, if set, is called exactly once when the mid-stream error
	// frame is emitted. It lets the proxy record that the mid-stream path (rather
	// than the pre-header 499 path) fired for this request, keeping the two
	// branches observable.
	onMidStreamPreempt func()
}

func newSSEMeteredReader(src io.ReadCloser, m providers.Meter, a Admission, mm *metrics, prov string) io.ReadCloser {
	return &sseMeteredReader{src: src, meter: m, adm: a, metrics: mm, provider: prov}
}

func (r *sseMeteredReader) Read(p []byte) (int, error) {
	// If the arbiter preempted this request after headers were already flushed
	// (streamed==true), the 200 status line can no longer be rewritten to 499.
	// Surface the preempt to the client instead by injecting a terminating SSE
	// error frame and then failing the copy non-gracefully so the body ends in
	// an error event, not a clean EOF (fix-mid-stream-preempt-surfaces-truncated
	// -200-not-499). This top guard handles the case where the preempt latched
	// between two Reads (src is idle).
	if r.adm.Preempted() && r.streamed.Load() {
		return r.emitPreemptFrame(p)
	}

	n, err := r.src.Read(p)
	if n > 0 {
		r.streamed.Store(true)
		r.consume(p[:n])
	}
	if errors.Is(err, io.EOF) {
		r.flush()
	}
	// The common mid-stream trigger: cancelling the admission context tears the
	// upstream connection down, so the src.Read we were blocked in returns an
	// error (EOF / context-cancelled / connection reset) *in the same call* the
	// preempt fired. A raw EOF here would look to the client like a clean short
	// completion — exactly the undetectable truncated-200 this fix closes. When
	// preempted mid-stream, forward whatever real bytes we got first, then begin
	// the injected error frame on the next Read (bytes and the frame can't share
	// one Read return, which carries a single (n, err) pair).
	if err != nil && r.adm.Preempted() && r.streamed.Load() {
		if n > 0 {
			return n, nil
		}
		return r.emitPreemptFrame(p)
	}
	return n, err
}

// emitPreemptFrame writes the terminating SSE error frame into p across as many
// Reads as the caller's buffer size requires, then returns errMidStreamPreempt
// so ReverseProxy's copy loop aborts the client stream non-gracefully. It is
// idempotent: the frame is emitted exactly once even though the preempt stays
// latched across every subsequent Read.
func (r *sseMeteredReader) emitPreemptFrame(p []byte) (int, error) {
	if r.midStreamStarted.CompareAndSwap(false, true) {
		if r.onMidStreamPreempt != nil {
			r.onMidStreamPreempt()
		}
		n := copy(p, midStreamPreemptEvent)
		if n < len(midStreamPreemptEvent) {
			// Caller buffer smaller than the whole frame: forward what fits now
			// and stash the remainder for subsequent Reads before erroring.
			r.mu.Lock()
			r.errFrameLeft = append([]byte(nil), midStreamPreemptEvent[n:]...)
			r.mu.Unlock()
			return n, nil
		}
		return n, errMidStreamPreempt
	}
	// Frame already started: drain any stashed remainder, then error.
	r.mu.Lock()
	if len(r.errFrameLeft) > 0 {
		n := copy(p, r.errFrameLeft)
		r.errFrameLeft = r.errFrameLeft[n:]
		left := len(r.errFrameLeft)
		r.mu.Unlock()
		if left > 0 {
			return n, nil
		}
		return n, errMidStreamPreempt
	}
	r.mu.Unlock()
	return 0, errMidStreamPreempt
}

func (r *sseMeteredReader) Close() error {
	r.flush()
	return r.src.Close()
}

func (r *sseMeteredReader) consume(chunk []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending.Write(chunk)
	for {
		buf := r.pending.Bytes()
		// SSE separates events with a blank line, which on the wire is EITHER
		// "\n\n" (LF) OR "\r\n\r\n" (CRLF). Real Anthropic/OpenAI gateways and
		// TLS-terminating proxies frequently emit CRLF, and "\r\n\r\n" contains
		// no "\n\n" substring, so splitting on "\n\n" alone never frames a
		// CRLF stream incrementally — every event would pile up until EOF and
		// collapse into one mis-attributed pseudo-event. Take whichever
		// separator appears first.
		idx, sep := firstEventBoundary(buf)
		if idx < 0 {
			return
		}
		event := append([]byte(nil), buf[:idx]...)
		r.pending.Next(idx + sep)
		r.processEvent(event)
	}
}

// firstEventBoundary returns the index of the earliest SSE event separator in
// buf and the length of that separator (2 for "\n\n", 4 for "\r\n\r\n"), or
// (-1, 0) when neither is present yet. When both appear, the one starting at the
// lower index wins; on a tie at the same index the longer CRLF form is preferred
// so its trailing "\r\n" isn't left dangling at the head of the next event.
func firstEventBoundary(buf []byte) (int, int) {
	lf := bytes.Index(buf, []byte("\n\n"))
	crlf := bytes.Index(buf, []byte("\r\n\r\n"))
	switch {
	case lf < 0 && crlf < 0:
		return -1, 0
	case crlf < 0:
		return lf, 2
	case lf < 0:
		return crlf, 4
	case crlf <= lf:
		return crlf, 4
	default:
		return lf, 2
	}
}

func (r *sseMeteredReader) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending.Len() == 0 {
		return
	}
	// Treat the trailing fragment as an event so usage in the last chunk of a
	// non-newline-terminated stream still lands.
	event := append([]byte(nil), r.pending.Bytes()...)
	r.pending.Reset()
	if len(bytes.TrimSpace(event)) > 0 {
		r.processEvent(event)
	}
}

func (r *sseMeteredReader) processEvent(raw []byte) {
	var (
		eventName string
		dataBuf   bytes.Buffer
	)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		switch {
		case bytes.HasPrefix(line, []byte("event:")):
			eventName = string(bytes.TrimSpace(line[len("event:"):]))
		case bytes.HasPrefix(line, []byte("data:")):
			// Per the SSE spec, multiple data: lines per event are joined with
			// "\n". Per-line leading single space (the spec's "one optional
			// space") is stripped.
			payload := line[len("data:"):]
			if len(payload) > 0 && payload[0] == ' ' {
				payload = payload[1:]
			}
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.Write(payload)
		}
	}
	if dataBuf.Len() == 0 {
		return
	}
	in, out := r.meter.Observe(eventName, dataBuf.Bytes())
	r.report(in, out)
}

func (r *sseMeteredReader) report(in, out int64) {
	if in > 0 {
		r.adm.AddInput(in)
		r.metrics.InputTokens.WithLabelValues(r.provider, r.adm.GroupPath()).Add(float64(in))
	}
	if out > 0 {
		r.adm.AddOutput(out)
		r.metrics.OutputTokens.WithLabelValues(r.provider, r.adm.GroupPath()).Add(float64(out))
	}
}

// maxUsageBufferBytes caps how many bytes a jsonMeteredReader retains in
// memory to locate the `usage` object on EOF
// (fix-jsonmeteredreader-buffers-entire-body). Previously the reader buffered
// the ENTIRE non-streamed body — a big embeddings batch or long buffered
// completion kept a full second copy of the body per in-flight request,
// scaling memory with concurrency×body (an OOM/DoS vector on the hot path)
// even though only the small trailing usage object is needed.
//
// 64 KiB comfortably holds the usage block of every provider shape we parse
// (Anthropic / OpenAI / Bedrock all emit `usage` near the END of the JSON
// object, after content), while keeping worst-case retained memory bounded
// regardless of body size.
const maxUsageBufferBytes = 64 << 10

// jsonMeteredReader copies a non-streamed JSON response to the client as bytes
// arrive (so latency isn't bumped) and parses usage on EOF. To bound memory it
// retains only a sliding TAIL of at most maxUsageBufferBytes — sufficient
// because every provider shape places `usage` at the end of the body — instead
// of the whole response.
//
// It also surfaces a mid-stream preempt (fix-json-mid-stream-preempt-not-surfaced):
// once at least one body byte has been forwarded the 200 status line + headers
// are irrevocably committed, so (like sseMeteredReader) a preempt can no longer
// be rewritten to 499. Instead it fires onMidStreamPreempt (which the proxy
// wires to increment tokenctl_preempt_signal_total{path="mid_stream"}) and
// returns a non-EOF error so httputil's copy loop aborts non-gracefully — the
// client sees a truncated body / JSON parse error rather than a clean
// completion, and the preempt is counted. This is the JSON half of the v0.5.0
// mid-stream-preempt contract, previously wired only into the SSE reader.
type jsonMeteredReader struct {
	src      io.ReadCloser
	meter    providers.Meter
	adm      Admission
	metrics  *metrics
	provider string

	mu    sync.Mutex
	tail  []byte // last <= maxUsageBufferBytes bytes seen
	total int64  // total bytes observed (for diagnostics)
	done  atomic.Bool

	// streamed latches once at least one byte has been forwarded to the client,
	// i.e. once the 200 status line + headers are irrevocably committed. It is
	// what distinguishes a pre-header preempt (handled as 499 upstream in
	// ModifyResponse/ErrorHandler) from a mid-stream one that must instead be
	// surfaced via the non-graceful abort here.
	streamed atomic.Bool
	// midStreamStarted latches once onMidStreamPreempt has fired so the
	// callback (and the mid_stream counter it increments) runs exactly once
	// even if the preempt stays latched across Reads.
	midStreamStarted atomic.Bool
	// onMidStreamPreempt, if set, is called exactly once when the mid-stream
	// preempt is surfaced. It lets the proxy record that the mid-stream path
	// (rather than the pre-header 499 path) fired for this request, keeping the
	// two branches observable — mirroring sseMeteredReader.onMidStreamPreempt.
	onMidStreamPreempt func()
}

func newJSONMeteredReader(src io.ReadCloser, m providers.Meter, a Admission, mm *metrics, prov string) io.ReadCloser {
	return &jsonMeteredReader{
		src:      src,
		meter:    m,
		adm:      a,
		metrics:  mm,
		provider: prov,
		tail:     make([]byte, 0, maxUsageBufferBytes),
	}
}

func (r *jsonMeteredReader) Read(p []byte) (int, error) {
	// If the arbiter preempted this request after headers were already flushed
	// (streamed==true), the 200 status line can no longer be rewritten to 499.
	// Surface the preempt instead by counting it under "mid_stream" and
	// aborting the copy non-gracefully (a non-EOF error) so the client sees a
	// truncated body / JSON parse error rather than a clean completion
	// (fix-json-mid-stream-preempt-not-surfaced). This top guard handles the
	// case where the preempt latched between two Reads (src is idle).
	if r.adm.Preempted() && r.streamed.Load() {
		return r.emitMidStreamPreempt()
	}

	n, err := r.src.Read(p)
	if n > 0 {
		r.streamed.Store(true)
		r.appendTail(p[:n])
	}
	if errors.Is(err, io.EOF) {
		r.finalize()
	}
	// The common mid-stream trigger: cancelling the admission context tears the
	// upstream connection down, so the src.Read we were blocked in returns an
	// error (EOF / context-cancelled / connection reset) *in the same call* the
	// preempt fired. A raw EOF / clean error here would read to the client like
	// a normal short completion — exactly the undetectable truncated-200 this
	// fix closes. When preempted mid-stream, forward whatever real bytes we got
	// first, then surface the preempt on the next Read (bytes and the abort
	// can't share one Read return, which carries a single (n, err) pair).
	if err != nil && r.adm.Preempted() && r.streamed.Load() {
		if n > 0 {
			return n, nil
		}
		return r.emitMidStreamPreempt()
	}
	return n, err
}

// emitMidStreamPreempt fires the onMidStreamPreempt callback exactly once and
// returns errMidStreamPreempt so ReverseProxy's copy loop aborts the client
// stream non-gracefully. There is no body frame to inject for JSON (unlike the
// SSE reader's terminating error event) — a truncated body that fails to parse
// IS the client-visible signal — so the abort itself is the surface.
func (r *jsonMeteredReader) emitMidStreamPreempt() (int, error) {
	if r.midStreamStarted.CompareAndSwap(false, true) {
		if r.onMidStreamPreempt != nil {
			r.onMidStreamPreempt()
		}
	}
	return 0, errMidStreamPreempt
}

// appendTail keeps only the last maxUsageBufferBytes bytes of the stream so
// per-request memory is O(cap) regardless of body size.
func (r *jsonMeteredReader) appendTail(chunk []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += int64(len(chunk))
	if len(chunk) >= maxUsageBufferBytes {
		// This chunk alone overflows the window: keep only its tail.
		r.tail = append(r.tail[:0], chunk[len(chunk)-maxUsageBufferBytes:]...)
		return
	}
	r.tail = append(r.tail, chunk...)
	if len(r.tail) > maxUsageBufferBytes {
		// Drop the oldest bytes to stay within the cap.
		drop := len(r.tail) - maxUsageBufferBytes
		r.tail = append(r.tail[:0], r.tail[drop:]...)
	}
}

func (r *jsonMeteredReader) Close() error {
	r.finalize()
	return r.src.Close()
}

func (r *jsonMeteredReader) finalize() {
	if !r.done.CompareAndSwap(false, true) {
		return
	}
	r.mu.Lock()
	tail := r.tail
	total := r.total
	r.mu.Unlock()
	if len(tail) == 0 {
		return
	}

	// If the whole body fit inside the cap, the tail IS the complete response —
	// hand it to the meter verbatim. Otherwise the tail is a front-truncated
	// fragment that won't parse as JSON, so reconstruct a minimal valid
	// document carrying just the (top-level) usage signal the meters need
	// (fix-jsonmeteredreader-buffers-entire-body). usage always lives at the
	// END of the body, so it is present in the retained tail.
	body := tail
	if total > int64(len(tail)) {
		if reconstructed, ok := reconstructUsageJSON(tail); ok {
			body = reconstructed
		} else {
			// Couldn't locate a usage object in the tail (truncated mid-object
			// or an unmetered shape): skip attribution rather than feed the
			// meter invalid JSON. This matches the documented "what's metered"
			// limitation for exotic bodies.
			return
		}
	}

	in, out := r.meter.Observe("", body)
	if in > 0 {
		r.adm.AddInput(in)
		r.metrics.InputTokens.WithLabelValues(r.provider, r.adm.GroupPath()).Add(float64(in))
	}
	if out > 0 {
		r.adm.AddOutput(out)
		r.metrics.OutputTokens.WithLabelValues(r.provider, r.adm.GroupPath()).Add(float64(out))
	}
}

// reconstructUsageJSON scans a (possibly front-truncated) JSON fragment for the
// last top-level `"usage": { ... }` object and the Llama-style flat fields
// (prompt_token_count / generation_token_count) and returns a minimal valid
// JSON document the provider meters can parse. It returns ok=false when no
// usage signal is found. This is what lets the metered reader keep only a
// bounded tail of a large non-streamed body instead of the whole thing.
func reconstructUsageJSON(frag []byte) ([]byte, bool) {
	parts := make([][]byte, 0, 3)

	if obj := lastJSONObjectForKey(frag, "usage"); obj != nil {
		parts = append(parts, append([]byte(`"usage":`), obj...))
	}
	for _, k := range []string{"prompt_token_count", "generation_token_count"} {
		if v := lastJSONNumberForKey(frag, k); v != nil {
			parts = append(parts, append(append([]byte{'"'}, k...), append([]byte(`":`), v...)...))
		}
	}
	if len(parts) == 0 {
		return nil, false
	}
	out := bytes.Join(parts, []byte{','})
	doc := make([]byte, 0, len(out)+2)
	doc = append(doc, '{')
	doc = append(doc, out...)
	doc = append(doc, '}')
	return doc, true
}

// lastJSONObjectForKey finds the last occurrence of "key": and returns the
// balanced { ... } object that follows, or nil if the value isn't a complete
// object within frag.
func lastJSONObjectForKey(frag []byte, key string) []byte {
	needle := []byte(`"` + key + `"`)
	start := bytes.LastIndex(frag, needle)
	if start < 0 {
		return nil
	}
	i := start + len(needle)
	// Skip whitespace and the ':'.
	for i < len(frag) && (frag[i] == ' ' || frag[i] == '\t' || frag[i] == '\n' || frag[i] == '\r' || frag[i] == ':') {
		i++
	}
	if i >= len(frag) || frag[i] != '{' {
		return nil
	}
	depth := 0
	inStr := false
	esc := false
	for j := i; j < len(frag); j++ {
		c := frag[j]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return frag[i : j+1]
			}
		}
	}
	return nil // unbalanced — object truncated by the tail window
}

// lastJSONNumberForKey finds the last "key": <number> and returns the number
// literal, or nil if absent / not a bare number.
func lastJSONNumberForKey(frag []byte, key string) []byte {
	needle := []byte(`"` + key + `"`)
	start := bytes.LastIndex(frag, needle)
	if start < 0 {
		return nil
	}
	i := start + len(needle)
	for i < len(frag) && (frag[i] == ' ' || frag[i] == '\t' || frag[i] == '\n' || frag[i] == '\r' || frag[i] == ':') {
		i++
	}
	j := i
	for j < len(frag) {
		c := frag[j]
		if (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' {
			j++
			continue
		}
		break
	}
	if j == i {
		return nil
	}
	return frag[i:j]
}

// ---------------------------------------------------------------------------
// Prometheus metrics
// ---------------------------------------------------------------------------

type metrics struct {
	Registry        *prometheus.Registry
	RequestsTotal   *prometheus.CounterVec
	InputTokens     *prometheus.CounterVec
	OutputTokens    *prometheus.CounterVec
	DurationSeconds *prometheus.HistogramVec
	InFlightGauge   prometheus.Gauge
	// PreemptSignals counts how each preempt was surfaced to the client:
	// "pre_header" (499 status, no bytes streamed yet) vs "mid_stream" (SSE
	// error frame OR JSON body abort, injected after headers were flushed).
	// Keeps both branches of the preemption contract observable for both the
	// SSE and JSON response classes.
	PreemptSignals *prometheus.CounterVec
}

func newMetrics() *metrics {
	reg := prometheus.NewRegistry()
	m := &metrics{
		Registry: reg,
		RequestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "tokenctl",
				Name:      "requests_total",
				Help:      "Total proxied requests, by upstream provider and tree leaf.",
			},
			[]string{"provider", "group"},
		),
		InputTokens: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "tokenctl",
				Name:      "input_tokens_total",
				Help:      "Total input tokens metered from upstream usage, by provider and tree leaf.",
			},
			[]string{"provider", "group"},
		),
		OutputTokens: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "tokenctl",
				Name:      "output_tokens_total",
				Help:      "Total output tokens metered from upstream usage, by provider and tree leaf.",
			},
			[]string{"provider", "group"},
		),
		DurationSeconds: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: "tokenctl",
				Name:      "request_duration_seconds",
				Help:      "Wall-clock latency from admission to response close.",
				Buckets:   prometheus.ExponentialBuckets(0.05, 2, 10),
			},
			[]string{"provider", "group"},
		),
		InFlightGauge: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "tokenctl",
			Name:      "requests_in_flight",
			Help:      "Number of requests currently held by the proxy.",
		}),
		PreemptSignals: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "tokenctl",
				Name:      "preempt_signals_total",
				Help:      "Preempts surfaced to the client, by path: pre_header (499) vs mid_stream (SSE error frame / JSON body abort).",
			},
			[]string{"path"},
		),
	}
	reg.MustRegister(
		m.RequestsTotal,
		m.InputTokens,
		m.OutputTokens,
		m.DurationSeconds,
		m.InFlightGauge,
		m.PreemptSignals,
	)
	return m
}

// upstreamHostLabel renders host:port for metric label cardinality. Kept
// here (rather than per-request) so future cases that want a provider+host
// breakdown can call it without re-parsing.
//
//nolint:unused // reserved for m3 multi-region upstreams
func upstreamHostLabel(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Host
}
