package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/lease"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/provider"
)

// Server serves short-lived provider leases to authenticated client machines.
type Server struct {
	authTokens [][]byte
	providers  map[string]provider.Provider
	logger     *slog.Logger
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
		mux:        http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /v1/status", s.requireAuth(s.handleStatus))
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
		hdr := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(hdr, prefix) {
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
			writeJSONError(w, http.StatusUnauthorized, "invalid bearer token")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	names := s.providerNames()
	statuses := make([]lease.ProviderStatus, 0, len(names))
	for _, name := range names {
		statuses = append(statuses, s.providers[name].Status(r.Context()))
	}
	writeJSON(w, http.StatusOK, lease.StatusResponse{
		Time:      time.Now().UTC(),
		Providers: statuses,
	})
}

func (s *Server) handleLease(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("provider")
	p, ok := s.providers[name]
	if !ok {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("unknown provider %q", name))
		return
	}

	var req lease.LeaseRequest
	if r.Body != nil {
		limited := http.MaxBytesReader(w, r.Body, 4096)
		body, err := io.ReadAll(limited)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid JSON request body")
				return
			}
		}
	}

	l, err := p.Lease(r.Context(), req.ForceRefresh)
	if err != nil {
		s.logger.Error("lease failed", "provider", name, "force_refresh", req.ForceRefresh, "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err := l.Validate(); err != nil {
		s.logger.Error("invalid lease generated", "provider", name, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "provider produced invalid lease")
		return
	}

	s.logger.Info("issued lease",
		"provider", name,
		"source", l.Source,
		"force_refresh", req.ForceRefresh,
		"expires_at", l.ExpiresAt,
	)
	writeJSON(w, http.StatusOK, l)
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
