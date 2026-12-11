package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
	"github.com/gstark/agent-cli-proxy/internal/provider"
)

// Server serves short-lived provider leases to authenticated client machines.
type Server struct {
	authTokens [][]byte
	providers  map[string]provider.Provider
	logger     *slog.Logger
	events     *eventLog
	mux        *http.ServeMux
}

func New(authTokens []string, providers map[string]provider.Provider, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	toks := make([][]byte, 0, len(authTokens))
	for _, t := range authTokens {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			toks = append(toks, []byte(trimmed))
		}
	}
	s := &Server{
		authTokens: toks,
		providers:  providers,
		logger:     logger,
		events:     newEventLog(defaultEventBufferSize),
		mux:        http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /v1/status", s.requireAuth(s.handleStatus))
	s.mux.HandleFunc("GET /v1/logs", s.requireAuth(s.handleLogs))
	s.mux.HandleFunc("POST /v1/lease/{provider}", s.requireAuth(s.handleLease))
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

// ListenAndServe starts the HTTP(S) server and shuts down cleanly when ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context, cfg config.ServerConfig) error {
	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		var err error
		if cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
			s.logger.Info("starting agent-cli-proxy server (TLS)", "listen", cfg.Listen, "providers", s.providerNames())
			err = httpSrv.ListenAndServeTLS(config.ExpandPath(cfg.TLSCertFile), config.ExpandPath(cfg.TLSKeyFile))
		} else {
			s.logger.Info("starting agent-cli-proxy server", "listen", cfg.Listen, "providers", s.providerNames())
			err = httpSrv.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		return <-errCh
	case err := <-errCh:
		return err
	}
}

func (s *Server) providerNames() []string {
	names := make([]string, 0, len(s.providers))
	for name := range s.providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		hdr := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(hdr, prefix) {
			s.recordRequest(r, start, r.PathValue("provider"), http.StatusUnauthorized, false, "", nil, "missing bearer token")
			writeJSONError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		presented := []byte(strings.TrimSpace(hdr[len(prefix):]))
		ok := false
		for _, tok := range s.authTokens {
			if len(presented) == len(tok) && subtle.ConstantTimeCompare(presented, tok) == 1 {
				ok = true
			}
		}
		if !ok {
			s.recordRequest(r, start, r.PathValue("provider"), http.StatusUnauthorized, false, "", nil, "invalid bearer token")
			writeJSONError(w, http.StatusUnauthorized, "invalid bearer token")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	s.recordRequest(r, start, "", http.StatusOK, false, "", nil, "")
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	names := s.providerNames()
	statuses := make([]lease.ProviderStatus, 0, len(names))
	for _, name := range names {
		statuses = append(statuses, s.providers[name].Status(r.Context()))
	}
	writeJSON(w, http.StatusOK, lease.StatusResponse{
		Time:      time.Now().UTC(),
		Providers: statuses,
	})
	s.recordRequest(r, start, "", http.StatusOK, false, "", nil, "")
}

func (s *Server) handleLease(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	name := r.PathValue("provider")
	p, ok := s.providers[name]
	if !ok {
		msg := fmt.Sprintf("unknown provider %q", name)
		s.recordRequest(r, start, name, http.StatusNotFound, false, "", nil, msg)
		writeJSONError(w, http.StatusNotFound, msg)
		return
	}

	var req lease.LeaseRequest
	if r.Body != nil {
		limited := http.MaxBytesReader(w, r.Body, 4096)
		body, err := io.ReadAll(limited)
		if err != nil {
			s.recordRequest(r, start, name, http.StatusBadRequest, false, "", nil, "failed to read request body")
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				s.recordRequest(r, start, name, http.StatusBadRequest, false, "", nil, "invalid JSON request body")
				writeJSONError(w, http.StatusBadRequest, "invalid JSON request body")
				return
			}
		}
	}

	l, err := p.Lease(r.Context(), req.ForceRefresh)
	if err != nil {
		s.logger.Error("lease failed", "provider", name, "force_refresh", req.ForceRefresh, "err", err)
		s.recordRequest(r, start, name, http.StatusServiceUnavailable, req.ForceRefresh, "", nil, err.Error())
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err := l.Validate(); err != nil {
		s.logger.Error("invalid lease generated", "provider", name, "err", err)
		s.recordRequest(r, start, name, http.StatusInternalServerError, req.ForceRefresh, l.Source, l.ExpiresAt, "provider produced invalid lease")
		writeJSONError(w, http.StatusInternalServerError, "provider produced invalid lease")
		return
	}

	s.logger.Info("issued lease",
		"provider", name,
		"source", l.Source,
		"force_refresh", req.ForceRefresh,
		"expires_at", l.ExpiresAt,
	)
	s.recordRequest(r, start, name, http.StatusOK, req.ForceRefresh, l.Source, l.ExpiresAt, "")
	writeJSON(w, http.StatusOK, l)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tail := 50
	if raw := strings.TrimSpace(q.Get("tail")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid tail parameter")
			return
		}
		if n > defaultEventBufferSize {
			n = defaultEventBufferSize
		}
		tail = n
	}

	follow := true
	if raw := strings.TrimSpace(q.Get("follow")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid follow parameter")
			return
		}
		follow = b
	}

	providerFilter := strings.TrimSpace(q.Get("provider"))

	if !follow {
		recent := s.events.Recent(tail, providerFilter)
		if recent == nil {
			recent = []lease.RequestEvent{}
		}
		writeJSON(w, http.StatusOK, recent)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	// Clear the server's WriteTimeout for this long-lived SSE connection.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	recent, ch, cancel := s.events.Subscribe(tail, providerFilter)
	defer cancel()

	writeEvent := func(ev lease.RequestEvent) error {
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.ID, b); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	for _, ev := range recent {
		if err := writeEvent(ev); err != nil {
			return
		}
	}

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			if providerFilter != "" && ev.Provider != providerFilter {
				continue
			}
			if err := writeEvent(ev); err != nil {
				return
			}
		}
	}
}

func (s *Server) recordRequest(r *http.Request, start time.Time, providerName string, status int, forceRefresh bool, source string, expiresAt *time.Time, errMsg string) {
	s.events.Record(lease.RequestEvent{
		Time:         start.UTC(),
		Method:       r.Method,
		Path:         r.URL.Path,
		Provider:     providerName,
		RemoteAddr:   clientRemoteAddr(r),
		Status:       status,
		DurationMs:   time.Since(start).Milliseconds(),
		ForceRefresh: forceRefresh,
		Source:       source,
		ExpiresAt:    expiresAt,
		Error:        errMsg,
	})
}

func clientRemoteAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if first, _, _ := strings.Cut(xff, ","); strings.TrimSpace(first) != "" {
				return strings.TrimSpace(first)
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
	}
	return host
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
