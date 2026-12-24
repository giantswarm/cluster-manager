package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/giantswarm/cluster-manager/internal/api"
)

// recordSpans installs an in-memory tracer provider and the W3C propagator
// as the globals tracing.Init installs, restoring the previous ones after
// the test.
func recordSpans(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevProvider, prevPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(prevProvider)
		otel.SetTextMapPropagator(prevPropagator)
	})
	return exporter
}

func postMCP(t *testing.T, url, sessionID, traceparent, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/mcp", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set(mcpserver.HeaderKeySessionID, sessionID)
	}
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return resp
}

func TestToolCallIsTracedAndJoinsTheCallersTrace(t *testing.T) {
	exporter := recordSpans(t)

	mcpSrv := api.NewMCPServer(nil, "test")
	mcpSrv.AddTool(mcp.NewTool("echo"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	srv, err := New(Config{Addr: "127.0.0.1:0", MCPEnabled: true}, mcpSrv, nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(ts.URL + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
	}
	require.Empty(t, exporter.GetSpans(), "the probes are not traced")

	init := postMCP(t, ts.URL, "", "", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	sessionID := init.Header.Get(mcpserver.HeaderKeySessionID)
	exporter.Reset()

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	postMCP(t, ts.URL, sessionID, "00-"+traceID+"-00f067aa0ba902b7-01",
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)

	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range exporter.GetSpans().Snapshots() {
		require.Equal(t, traceID, s.SpanContext().TraceID().String(), "span %s joins the caller's trace", s.Name())
		byName[s.Name()] = s
	}
	require.Contains(t, byName, "POST /mcp")
	require.Contains(t, byName, "mcp.tools/call")
	require.Contains(t, byName, "tool.echo")

	httpSpan := byName["POST /mcp"]
	require.Equal(t, "00f067aa0ba902b7", httpSpan.Parent().SpanID().String())
	call := byName["mcp.tools/call"]
	require.Equal(t, trace.SpanKindServer, call.SpanKind())
	require.Equal(t, httpSpan.SpanContext().SpanID(), call.Parent().SpanID())
	attrs := map[string]string{}
	for _, kv := range call.Attributes() {
		attrs[string(kv.Key)] = kv.Value.String()
	}
	require.Equal(t, "echo", attrs[api.AttrGenAIToolName])
	require.Equal(t, "echo", attrs["mcp.tool.name"])
	require.Equal(t, "tools/call", attrs["mcp.method"])
	require.Equal(t, call.SpanContext().SpanID(), byName["tool.echo"].Parent().SpanID())
}

func TestSignInCallbackSpanHidesTheCodeAndState(t *testing.T) {
	exporter := recordSpans(t)

	srv, err := New(Config{Addr: "127.0.0.1:0"}, nil, nil)
	require.NoError(t, err)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/oauth/callback?code=one-time-code&state=sealed-state&iss=dex")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	query := ""
	for _, kv := range spans[0].Attributes {
		if kv.Key == "url.query" {
			query = kv.Value.AsString()
		}
	}
	require.Equal(t, "code=REDACTED&state=REDACTED&iss=dex", query)
}
