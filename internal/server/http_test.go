package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-toolkit/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/cluster-manager/internal/api"
)

func TestProbesAndMCPWithoutOAuth(t *testing.T) {
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true}, api.NewMCPServer(nil, "test"), nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	get := func(path string) int {
		resp, err := http.Get(ts.URL + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusOK, get("/healthz"))
	assert.Equal(t, http.StatusOK, get("/readyz"))
	assert.Equal(t, http.StatusNotFound, get("/api/v1/clusters"), "there is no REST API")
	assert.NotEqual(t, http.StatusNotFound, get("/mcp"), "the MCP endpoint is mounted")
}

// A body beyond the bound is refused, and the endpoint keeps answering.
func TestMCPBodyIsBounded(t *testing.T) {
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true}, api.NewMCPServer(nil, "test"), nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	post := func(body string) int {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("x", maxMCPBodyBytes) + `"}}`
	assert.GreaterOrEqual(t, post(big), 400)
	assert.Equal(t, http.StatusOK, post(`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`))
}

// A browser request from a foreign origin is refused; one without an Origin,
// from the server's own origin or from a trusted one passes. A proxy's Host
// is admitted once listed.
func TestMCPOriginPolicy(t *testing.T) {
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true, Origins: httpx.OriginPolicy{
		AllowedHosts:   []string{"mcp.example.com"},
		TrustedOrigins: []string{"https://portal.example.com"},
	}}, api.NewMCPServer(nil, "test"), nil)
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		host, origin string
		want         int
	}{
		"no origin":      {"mcp.example.com", "", http.StatusOK},
		"own origin":     {"mcp.example.com", "https://mcp.example.com", http.StatusOK},
		"trusted origin": {"mcp.example.com", "https://portal.example.com", http.StatusOK},
		"foreign origin": {"mcp.example.com", "https://evil.example", http.StatusForbidden},
		"unlisted host":  {"evil.example", "", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(body))
			r.Host = tc.host
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)
			assert.Equal(t, tc.want, w.Code, w.Body.String())
		})
	}
}
