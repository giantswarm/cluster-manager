// Package server assembles the single HTTP listener: health endpoints and the
// MCP streamable-HTTP endpoint (optionally behind OAuth). cluster-manager has
// no REST API: MCP is its only surface, the rule every platform manager
// follows.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/giantswarm/mcp-toolkit/telemetry/tracing"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// Config configures the listener.
type Config struct {
	Addr       string
	MCPEnabled bool
	MCPPath    string
	// OAuth, when set, makes the server an OAuth 2.1 resource server: the MCP
	// endpoint requires a bearer token the platform IdP
	// issued (forwarded by muster / sent by the portal) or this server's own,
	// and every call carries the caller's identity. Off: anonymous, acting as
	// the ServiceAccount — only for a server nothing but a trusted proxy can
	// reach.
	OAuth *OAuthConfig
	// Origins names the Host values a proxy in front of the listener keeps
	// and the browser origins trusted on the MCP endpoint
	// (httpx.OriginPolicyFromEnv). Empty: same-origin browsers and clients
	// without browser headers only.
	Origins httpx.OriginPolicy
}

// Server is the assembled HTTP server.
type Server struct {
	http  *http.Server
	oauth *oauthRuntime
	log   *slog.Logger
}

// New builds the server.
func New(cfg Config, mcpSrv *mcpserver.MCPServer, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	if cfg.MCPPath == "" {
		cfg.MCPPath = "/mcp"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	s := &Server{log: log}
	if cfg.OAuth != nil {
		o, err := newOAuth(*cfg.OAuth, cfg.MCPPath, log)
		if err != nil {
			return nil, err
		}
		o.register(mux)
		s.oauth = o
	}

	if cfg.MCPEnabled && mcpSrv != nil {
		// mcp-go reads a POST body whole before validating it
		// (CVE-2026-108859): the bound keeps that read small.
		mcpHandler := mcpserver.NewStreamableHTTPServer(mcpSrv, mcpserver.WithEndpointPath(cfg.MCPPath), mcpserver.WithAllowedHosts(cfg.Origins.AllowedHosts...))
		protected, err := httpx.ProtectOriginWith(s.guard(mcpHandler), cfg.Origins)
		if err != nil {
			return nil, fmt.Errorf("MCP origin policy: %w", err)
		}
		mux.Handle(cfg.MCPPath, http.MaxBytesHandler(protected, maxMCPBodyBytes))
	}

	s.http = &http.Server{
		Addr:              cfg.Addr,
		Handler:           tracing.HTTPHandler(mux, "cluster-manager"),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: MCP streams outlive any fixed value.
		IdleTimeout: 120 * time.Second,
	}
	return s, nil
}

// maxMCPBodyBytes bounds an MCP request body.
const maxMCPBodyBytes = 1 << 20

// guard requires an authenticated caller when OAuth is on.
func (s *Server) guard(next http.Handler) http.Handler {
	if s.oauth == nil {
		return next
	}
	return s.oauth.protect(next)
}

// Handler exposes the mux (tests).
func (s *Server) Handler() http.Handler { return s.http.Handler }

// Run serves until ctx is done, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("listening", "addr", s.http.Addr)
		if err := s.http.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if s.oauth != nil {
		s.oauth.shutdown(shutdownCtx)
	}
	if err := s.http.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	s.log.Info("server stopped")
	return nil
}
