package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestChartIsReadAgainWhenItsTagIsPushedAgain: the cache follows the
// manifest's digest, not the tag, so a re-pushed tag serves the new archive.
func TestChartIsReadAgainWhenItsTagIsPushedAgain(t *testing.T) {
	reg := newFakeRegistry(t)
	reg.add("charts/acme/app", "1.0.0", Archive(t, "app", map[string]string{"values.yaml": "a: 1\n"}))
	c := reg.client()
	ref := Ref{Host: reg.host(), Path: "charts/acme/app"}

	first, err := c.Chart(context.Background(), ref, "1.0.0")
	require.NoError(t, err)
	assert.Equal(t, "a: 1\n", string(first.File("values.yaml")))

	reg.add("charts/acme/app", "1.0.0", Archive(t, "app", map[string]string{"values.yaml": "a: 2\n"}))
	second, err := c.Chart(context.Background(), ref, "1.0.0")
	require.NoError(t, err)
	assert.Equal(t, "a: 2\n", string(second.File("values.yaml")))
}

// privateRegistry answers a Bearer challenge whose token endpoint wants the
// registry's username and password, and serves one tag list.
func privateRegistry(t *testing.T, realm func(server *httptest.Server) string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "reader" || pass != "s3cret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "private"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer private" {
			w.Header().Set("Www-Authenticate", `Bearer realm="`+realm(srv)+`",service="private"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tags": []string{"1.0.0"}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func hostOf(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "https://") }

// TestCredentialReachesTheTokenEndpoint: a configured read credential is
// presented to the token endpoint; without one the registry refuses.
func TestCredentialReachesTheTokenEndpoint(t *testing.T) {
	srv := privateRegistry(t, func(s *httptest.Server) string { return s.URL + "/token" })
	ref := Ref{Host: hostOf(srv), Path: "charts/private/app"}

	anon := &Client{HTTP: srv.Client()}
	_, err := anon.Tags(context.Background(), ref)
	require.Error(t, err)

	c := &Client{HTTP: srv.Client(), Credentials: func(host string) (Credential, bool, error) {
		if host != hostOf(srv) {
			return Credential{}, false, nil
		}
		return Credential{Username: "reader", Password: "s3cret"}, true, nil
	}}
	tags, err := c.Tags(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.0.0"}, tags)
}

// TestTokenRealmOverHTTPSOnly: a challenge naming a plain-http token
// endpoint is refused before any request reaches it.
func TestTokenRealmOverHTTPSOnly(t *testing.T) {
	var reached bool
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	t.Cleanup(plain.Close)
	srv := privateRegistry(t, func(*httptest.Server) string { return plain.URL + "/token" })
	c := &Client{HTTP: srv.Client(), Credentials: func(string) (Credential, bool, error) {
		return Credential{Username: "reader", Password: "s3cret"}, true, nil
	}}
	_, err := c.Tags(context.Background(), Ref{Host: hostOf(srv), Path: "charts/x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not https")
	assert.False(t, reached, "the credential never travels to a plain-http realm")
}

// TestBasicChallenge: a registry answering a Basic challenge gets the host's
// credential on the retried request, and a clear refusal without one.
func TestBasicChallenge(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "reader" || pass != "s3cret" {
			w.Header().Set("Www-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tags": []string{"2.0.0"}})
	}))
	t.Cleanup(srv.Close)
	ref := Ref{Host: hostOf(srv), Path: "charts/x"}

	_, err := (&Client{HTTP: srv.Client()}).Tags(context.Background(), ref)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "none is configured")

	c := &Client{HTTP: srv.Client(), Credentials: func(string) (Credential, bool, error) {
		return Credential{Username: "reader", Password: "s3cret"}, true, nil
	}}
	tags, err := c.Tags(context.Background(), ref)
	require.NoError(t, err)
	assert.Equal(t, []string{"2.0.0"}, tags)
}

// TestAllowList matches the exact host, case ignored, and nothing like it.
func TestAllowList(t *testing.T) {
	a, err := NewAllowList([]string{"gsoci.azurecr.io", " Registry.Example.com:5000 ", "", "gsoci.azurecr.io"})
	require.NoError(t, err)
	assert.Equal(t, []string{"gsoci.azurecr.io", "registry.example.com:5000"}, a.Hosts())
	for host, want := range map[string]bool{
		"gsoci.azurecr.io":              true,
		"GSOCI.azurecr.io":              true,
		"registry.example.com:5000":     true,
		"registry.example.com":          false,
		"gsoci.azurecr.io.evil.example": false,
		"evilgsoci.azurecr.io":          false,
		"gsoci.azurecr.io:443":          false,
		"gsociprivate.azurecr.io":       false,
	} {
		assert.Equal(t, want, a.Allows(Ref{Host: host, Path: "charts/x"}), host)
	}
	err = a.Check(Ref{Host: "evil.example", Path: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gsoci.azurecr.io, registry.example.com:5000")

	for _, bad := range []string{"https://gsoci.azurecr.io", "gsoci.azurecr.io/charts", "user@gsoci.azurecr.io"} {
		_, err := NewAllowList([]string{bad})
		assert.Error(t, err, bad)
	}
}

// TestDirCredentials reads one subdirectory per host, again on every lookup.
func TestDirCredentials(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "private.example.com")
	require.NoError(t, os.MkdirAll(host, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(host, "username"), []byte("reader\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(host, "password"), []byte("s3cret\n"), 0o600))
	creds := DirCredentials(dir)

	cred, ok, err := creds("Private.Example.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, Credential{Username: "reader", Password: "s3cret"}, cred)

	require.NoError(t, os.WriteFile(filepath.Join(host, "password"), []byte("rotated"), 0o600))
	cred, _, err = creds("private.example.com")
	require.NoError(t, err)
	assert.Equal(t, "rotated", cred.Password, "a rotated Secret is read on the next lookup")

	for _, anon := range []string{"gsoci.azurecr.io", "..", "../private.example.com", ""} {
		_, ok, err := creds(anon)
		require.NoError(t, err)
		assert.False(t, ok, anon)
	}
}
