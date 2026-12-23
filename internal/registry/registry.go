// Package registry reads Helm charts from an OCI registry the way Flux's
// source-controller does — the tag list of a repository, one chart archive
// by exact version — through the registry's pull flow: the bearer challenge
// the registry answers with is followed to its token endpoint (over https
// only), anonymously or with the read credential configured for the host, the
// token cached per scope. It exists so a tool can read what a chart *would*
// install (the serving presets the connectivity chart ships, an app's default
// values and values schema) before any release of it is on the cluster.
package registry

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
)

// Media types of a Helm chart pushed as an OCI artifact.
const (
	mediaTypeOCIManifest = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeChartLayer  = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"

	// maxChartBytes bounds one chart archive: the platform's charts are a
	// few hundred KiB; anything past this is not a chart we compose from.
	maxChartBytes = 32 << 20
	// tagsPage is the page size asked of the tag list; the registry may
	// answer fewer and link to the next page.
	tagsPage = 1000
	// tokenSlack ends a token's cached life early, before its expiry.
	tokenSlack = 30 * time.Second
	// defaultTokenLife applies when the token endpoint names no expiry.
	defaultTokenLife = 5 * time.Minute
)

// Ref is one repository of a registry, from an `oci://<host>/<path>` URL.
type Ref struct {
	Host string
	Path string
}

// ParseRef parses `oci://<host>/<repository path>`.
func ParseRef(chartURL string) (Ref, error) {
	u, err := url.Parse(chartURL)
	if err != nil {
		return Ref{}, fmt.Errorf("chart URL %q: %w", chartURL, err)
	}
	if u.Scheme != "oci" || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return Ref{}, fmt.Errorf("chart URL %q: want oci://<registry>/<repository>", chartURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || strings.HasSuffix(u.Path, "/") {
		return Ref{}, fmt.Errorf("chart URL %q: want oci://<registry>/<repository>, without credentials, query, fragment, escapes or a trailing slash", chartURL)
	}
	p := strings.TrimPrefix(u.Path, "/")
	if !repositoryName.MatchString(p) || len(p) > maxRepositoryName {
		return Ref{}, fmt.Errorf("chart URL %q: %q is not a repository name (lowercase path components of letters and digits, separated by '.', '_', '__' or dashes)", chartURL, p)
	}
	return Ref{Host: u.Host, Path: p}, nil
}

// repositoryName is the OCI distribution spec's grammar of a repository
// name: what a chart's path may be, so that no caller-given path reaches the
// registry's URLs or a token scope as anything but a repository.
var repositoryName = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)

// maxRepositoryName bounds a repository name, as registries do.
const maxRepositoryName = 255

// String is the ref as an `oci://` URL.
func (r Ref) String() string { return "oci://" + r.Host + "/" + r.Path }

// Chart is one chart archive, unpacked: its files by path below the chart's
// root directory (`values.yaml`, `files/model-serving/presets/x.yaml`).
type Chart struct {
	Ref     Ref
	Version string
	Files   map[string][]byte
}

// File is the content of one file of the chart, nil when the chart has none
// at that path.
func (c *Chart) File(name string) []byte { return c.Files[name] }

// Glob lists the chart's files below a directory, sorted by path.
func (c *Chart) Glob(dir string) []string {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	var out []string
	for name := range c.Files {
		if strings.HasPrefix(name, prefix) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Credential is a registry's read credential: the username and password its
// token endpoint (or its Basic challenge) accepts.
type Credential struct {
	Username string
	Password string
}

// Credentials looks up the read credential of a registry host; ok is false
// for a host read anonymously.
type Credentials func(host string) (cred Credential, ok bool, err error)

// Client reads a registry, anonymously or with the host's read credential.
// Zero value ready with http.DefaultClient; a Client is safe for concurrent
// use and caches every chart it read by its manifest's digest (a tag can be
// pushed again; a digest names one content) and every token until its
// expiry.
type Client struct {
	// HTTP is the client every request goes through; nil is
	// http.DefaultClient with a 30 s timeout.
	HTTP *http.Client
	// Credentials is asked for a host's read credential when the registry
	// challenges a request; nil reads every registry anonymously.
	Credentials Credentials

	// CacheBytes bounds the charts kept in memory, by the size of their
	// files; zero is defaultCacheBytes. The least recently read chart goes
	// first.
	CacheBytes int64

	mu     sync.Mutex
	tokens map[string]token

	cacheMu sync.Mutex
	cache   chartCache
}

type token struct {
	value   string
	expires time.Time
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// Tags lists the repository's tags, every page followed.
func (c *Client) Tags(ctx context.Context, ref Ref) ([]string, error) {
	next := fmt.Sprintf("https://%s/v2/%s/tags/list?n=%d", ref.Host, ref.Path, tagsPage)
	var out []string
	for next != "" {
		resp, err := c.get(ctx, ref, next, "")
		if err != nil {
			return nil, fmt.Errorf("list tags of %s: %w", ref, err)
		}
		var body struct {
			Tags []string `json:"tags"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body)
		link := resp.Header.Get("Link")
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("list tags of %s: %w", ref, err)
		}
		out = append(out, body.Tags...)
		next = nextPage(ref, link)
	}
	return out, nil
}

// nextPage resolves the `Link: <url>; rel="next"` header against the
// registry; empty when there is no next page.
func nextPage(ref Ref, link string) string {
	for _, part := range strings.Split(link, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start, end := strings.Index(part, "<"), strings.Index(part, ">")
		if start < 0 || end <= start {
			continue
		}
		u, err := url.Parse(part[start+1 : end])
		if err != nil {
			continue
		}
		base := &url.URL{Scheme: "https", Host: ref.Host}
		return base.ResolveReference(u).String()
	}
	return ""
}

// Chart pulls one chart by exact version and unpacks it. The version's
// manifest is read on every call; the archive it names is read once per
// manifest digest, so a tag pushed again is read again.
func (c *Client) Chart(ctx context.Context, ref Ref, version string) (*Chart, error) {
	raw, err := c.manifest(ctx, ref, version)
	if err != nil {
		return nil, err
	}
	key := ref.String() + "@" + digestOf(raw)
	c.cacheMu.Lock()
	cached := c.cache.get(key)
	c.cacheMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	chart, err := c.pull(ctx, ref, version, raw)
	if err != nil {
		return nil, err
	}
	limit := c.CacheBytes
	if limit <= 0 {
		limit = defaultCacheBytes
	}
	c.cacheMu.Lock()
	c.cache.put(key, chart, limit)
	c.cacheMu.Unlock()
	return chart, nil
}

// maxManifestBytes bounds one manifest.
const maxManifestBytes = 1 << 20

// manifest reads the version's OCI manifest as the registry serves it.
func (c *Client) manifest(ctx context.Context, ref Ref, version string) ([]byte, error) {
	resp, err := c.get(ctx, ref, fmt.Sprintf("https://%s/v2/%s/manifests/%s", ref.Host, ref.Path, url.PathEscape(version)), mediaTypeOCIManifest)
	if err != nil {
		return nil, fmt.Errorf("pull %s %s: %w", ref, version, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("pull %s %s: manifest: %w", ref, version, err)
	}
	if len(raw) > maxManifestBytes {
		return nil, fmt.Errorf("pull %s %s: manifest larger than %d KiB", ref, version, maxManifestBytes>>10)
	}
	return raw, nil
}

// digestOf is the content digest of a manifest as the registry names it.
func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (c *Client) pull(ctx context.Context, ref Ref, version string, raw []byte) (*Chart, error) {
	var manifest struct {
		Layers []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int64  `json:"size"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return nil, fmt.Errorf("pull %s %s: manifest: %w", ref, version, err)
	}
	digest := ""
	for _, l := range manifest.Layers {
		if l.MediaType == mediaTypeChartLayer {
			digest = l.Digest
			break
		}
	}
	if digest == "" {
		return nil, fmt.Errorf("pull %s %s: the manifest carries no %s layer: not a Helm chart", ref, version, mediaTypeChartLayer)
	}
	resp, err := c.get(ctx, ref, fmt.Sprintf("https://%s/v2/%s/blobs/%s", ref.Host, ref.Path, digest), "")
	if err != nil {
		return nil, fmt.Errorf("pull %s %s: chart layer: %w", ref, version, err)
	}
	defer func() { _ = resp.Body.Close() }()
	files, err := unpack(io.LimitReader(resp.Body, maxChartBytes+1))
	if err != nil {
		return nil, fmt.Errorf("pull %s %s: chart layer %s: %w", ref, version, digest, err)
	}
	return &Chart{Ref: ref, Version: version, Files: files}, nil
}

// unpack reads a chart archive (a gzipped tar with one root directory) into
// files keyed by their path below that directory.
func unpack(r io.Reader) (map[string][]byte, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("not gzip: %w", err)
	}
	files := map[string][]byte{}
	tr := tar.NewReader(gz)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("not a tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(hdr.Name)
		if i := strings.Index(name, "/"); i >= 0 {
			name = name[i+1:]
		} else {
			continue // a file at the archive's root is not the chart's
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		if total += int64(len(data)); total > maxChartBytes {
			return nil, fmt.Errorf("larger than %d MiB", maxChartBytes>>20)
		}
		files[name] = data
	}
	return files, nil
}

// get performs one GET with the repository's pull token, following the
// registry's challenge once when it answers 401: a Bearer challenge to its
// token endpoint, a Basic challenge with the host's read credential.
func (c *Client) get(ctx context.Context, ref Ref, u, accept string) (*http.Response, error) {
	scope := "repository:" + ref.Path + ":pull"
	var basic *Credential
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if basic != nil {
			req.SetBasicAuth(basic.Username, basic.Password)
		} else if t := c.token(ref.Host, scope); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
		resp, err := c.http().Do(req)
		if err != nil {
			return nil, err
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			return resp, nil
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			challenge := resp.Header.Get("Www-Authenticate")
			_ = resp.Body.Close()
			if isBasic(challenge) {
				cred, ok, err := c.credential(ref.Host)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, fmt.Errorf("%s asks for a username and password and none is configured for it", ref.Host)
				}
				basic = &cred
				continue
			}
			if err := c.authenticate(ctx, ref.Host, scope, challenge); err != nil {
				return nil, err
			}
		default:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%s: HTTP %d %s", u, resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}
}

func (c *Client) token(host, scope string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tokens[host+" "+scope]
	if !ok || time.Now().After(t.expires) {
		return ""
	}
	return t.value
}

// credential is the host's read credential, if one is configured.
func (c *Client) credential(host string) (Credential, bool, error) {
	if c.Credentials == nil {
		return Credential{}, false, nil
	}
	cred, ok, err := c.Credentials(host)
	if err != nil {
		return Credential{}, false, fmt.Errorf("read credential of %s: %w", host, err)
	}
	return cred, ok, nil
}

// isBasic says whether a challenge asks for Basic authentication.
func isBasic(challenge string) bool {
	scheme, _, _ := strings.Cut(strings.TrimSpace(challenge), " ")
	return strings.EqualFold(scheme, "basic")
}

// authenticate follows a `Bearer realm=…,service=…` challenge to the
// registry's token endpoint for the repository's pull scope: with the host's
// read credential when one is configured, anonymously otherwise. The realm
// is followed over https only, so neither the credential nor the token
// travels in the clear.
func (c *Client) authenticate(ctx context.Context, host, scope, challenge string) error {
	params := bearerParams(challenge)
	realm := params["realm"]
	if realm == "" {
		return fmt.Errorf("%s answered 401 without a bearer challenge (%q)", host, challenge)
	}
	ru, err := url.Parse(realm)
	if err != nil || ru.Scheme != "https" || ru.Host == "" {
		return fmt.Errorf("%s names a token endpoint that is not https (%q): refused", host, realm)
	}
	q := ru.Query()
	q.Set("scope", scope)
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	ru.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ru.String(), nil)
	if err != nil {
		return err
	}
	cred, ok, err := c.credential(host)
	if err != nil {
		return err
	}
	if ok {
		req.SetBasicAuth(cred.Username, cred.Password)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("token for %s: %w", host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token for %s: HTTP %d", host, resp.StatusCode)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return fmt.Errorf("token for %s: %w", host, err)
	}
	value := body.AccessToken
	if value == "" {
		value = body.Token
	}
	if value == "" {
		return fmt.Errorf("token for %s: the token endpoint answered no token", host)
	}
	life := defaultTokenLife
	if body.ExpiresIn > 0 {
		life = time.Duration(body.ExpiresIn) * time.Second
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == nil {
		c.tokens = map[string]token{}
	}
	c.tokens[host+" "+scope] = token{value: value, expires: time.Now().Add(life - tokenSlack)}
	return nil
}

var bearerParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// bearerParams parses the key="value" pairs of a Bearer challenge.
func bearerParams(challenge string) map[string]string {
	out := map[string]string{}
	for _, m := range bearerParam.FindAllStringSubmatch(challenge, -1) {
		out[m[1]] = m[2]
	}
	return out
}

// Resolve picks the newest tag that satisfies a semver constraint — Flux's
// `spec.ref.semver` — after an optional regexp filter (`spec.ref.semverFilter`)
// on the raw tags. Tags that are no semantic version are skipped, as
// source-controller skips them. An empty result is an error naming the
// constraint.
func Resolve(tags []string, constraint, filter string) (string, error) {
	rng, err := semver.NewConstraint(constraint)
	if err != nil {
		return "", fmt.Errorf("version range %q: %w", constraint, err)
	}
	var re *regexp.Regexp
	if filter != "" {
		if re, err = regexp.Compile(filter); err != nil {
			return "", fmt.Errorf("semver filter %q: %w", filter, err)
		}
	}
	var (
		best    *semver.Version
		bestTag string
	)
	for _, tag := range tags {
		if re != nil && !re.MatchString(tag) {
			continue
		}
		v, err := semver.StrictNewVersion(tag)
		if err != nil {
			continue
		}
		if !rng.Check(v) {
			continue
		}
		if best == nil || v.GreaterThan(best) {
			best, bestTag = v, tag
		}
	}
	if best == nil {
		if filter != "" {
			return "", fmt.Errorf("no tag satisfies %q with filter %q among %d tag(s)", constraint, filter, len(tags))
		}
		return "", fmt.Errorf("no tag satisfies %q among %d tag(s)", constraint, len(tags))
	}
	return bestTag, nil
}
