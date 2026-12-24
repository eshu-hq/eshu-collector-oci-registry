// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-sdk/collector/transport"
)

const (
	defaultHTTPTimeout       = 30 * time.Second
	maxBlobReadBytes   int64 = 1 << 20
	// maxManifestReadBytes bounds one manifest or index response body. The
	// OCI Distribution spec lets registries reject manifests above 4 MiB, so a
	// larger body is not a manifest the collector should buffer.
	maxManifestReadBytes int64 = 4 << 20
)

// ErrResponseTooLarge reports a registry response body that exceeded the
// client's explicit read limit for its operation. The body is not buffered
// past the limit.
var ErrResponseTooLarge = errors.New("OCI registry response body exceeds the read limit")

// ErrDigestIntegrity reports manifest content that does not match the digest
// the registry or the caller named for it. Collectors fail closed on it rather
// than emitting facts for content whose identity cannot be trusted.
var ErrDigestIntegrity = errors.New("OCI manifest digest integrity check failed")

// ClientConfig configures the OCI Distribution HTTP client.
type ClientConfig struct {
	BaseURL     string
	Username    string
	Password    string
	BearerToken string
	Client      *http.Client
}

// Client performs bounded OCI Distribution API calls.
type Client struct {
	baseURL     *url.URL
	username    string
	password    string
	bearerToken string
	client      *http.Client

	// mu guards repositoryTokens. A discovery scan may share one Client across
	// concurrently scanned repositories.
	mu sync.Mutex
	// repositoryTokens holds bearer tokens minted from WWW-Authenticate
	// challenges, keyed by repository path, because Distribution token
	// services scope a token to one repository.
	repositoryTokens map[string]string
}

// ManifestResponse is the raw manifest response plus registry-reported
// descriptor metadata.
type ManifestResponse struct {
	Body      []byte
	Digest    string
	MediaType string
	SizeBytes int64
}

// BlobResponse is the raw blob response plus registry-reported media type.
type BlobResponse struct {
	Body      []byte
	Digest    string
	MediaType string
	SizeBytes int64
}

// ReferrersResponse is the descriptor list returned by the Referrers API or
// by the OCI 1.0 referrers tag schema fallback.
type ReferrersResponse struct {
	Referrers []oci.Descriptor
	// Truncated is true when pagination stopped before the registry reported
	// the last page: the page or referrer bound was reached, or a Link
	// continuation was malformed, cross-origin, or cyclic.
	Truncated bool
	// TagSchema is true when the registry answered the Referrers API with 404
	// and the referrers came from the OCI 1.0 "<alg>-<hex>" fallback tag.
	TagSchema bool
}

// NewClient creates a provider-neutral OCI Distribution client.
func NewClient(config ClientConfig) (*Client, error) {
	baseURL, err := transport.ParseBaseURL("oci distribution", config.BaseURL)
	if err != nil {
		return nil, err
	}
	if baseURL.Scheme != "http" && baseURL.Scheme != "https" {
		return nil, fmt.Errorf("oci distribution base_url scheme must be http or https")
	}
	client := config.Client
	if client == nil {
		client = transport.DefaultHTTPClient(defaultHTTPTimeout)
	}
	c := &Client{
		baseURL:     baseURL,
		username:    config.Username,
		password:    config.Password,
		bearerToken: config.BearerToken,
	}
	c.client = clientWithRedirectCredentialPolicy(client, baseURL.Hostname(), c)
	return c, nil
}

// clientWithRedirectCredentialPolicy returns an *http.Client that applies this
// Distribution client's per-hop credential policy without mutating the caller's
// client.
//
// The caller's client is often shared across Distribution clients for different
// registry hosts and credentials (HTTPProvider.HTTPClient is one shared knob for
// multi-target referrer fetches). Mutating its CheckRedirect would let the first
// Distribution client capture its registry host and credentials in a closure
// that every later client then reuses, dropping or misapplying Authorization on
// valid same-host redirects. To avoid that, this returns a shallow copy of the
// client that carries a CheckRedirect bound to this client's host and
// credentials. Transport, Timeout, Jar, and the other fields are preserved by
// the copy. A caller that already set CheckRedirect keeps full control of its
// redirect handling, so its policy is left untouched on the copy.
//
// Registries such as ECR answer manifest and blob fetches with a redirect to a
// presigned object-store URL on a different host. The original credential must
// follow redirects that stay on the registry host so same-host hops still
// authenticate, and it must never reach a different host because presigned
// stores reject an extra Authorization header and forwarding the credential
// would disclose it. net/http already enforces this in current releases, but it
// is a version-dependent default; owning the policy here keeps the behavior
// locked under the package's regression tests.
func clientWithRedirectCredentialPolicy(client *http.Client, registryHost string, c *Client) *http.Client {
	if client.CheckRedirect != nil {
		return client
	}
	copied := *client
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		// Start each hop with no inherited credential, then re-apply the
		// registry credential only when the hop stays on the registry host.
		// Same-host hops (ECR keeps manifest/blob auth on the registry host)
		// must re-authenticate; cross-host hops (presigned object stores)
		// must never receive the credential.
		req.Header.Del("Authorization")
		if strings.EqualFold(req.URL.Hostname(), registryHost) {
			c.applyAuth(req)
		}
		return nil
	}
	return &copied
}

// Ping validates that the base endpoint speaks the OCI Distribution API or
// returns a Distribution-compatible auth challenge.
func (c *Client) Ping(ctx context.Context) error {
	resp, err := c.do(ctx, "ping", http.MethodGet, "/v2/", nil)
	if err != nil {
		return err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized &&
		(resp.Header.Get("Docker-Distribution-Api-Version") != "" || resp.Header.Get("WWW-Authenticate") != "") {
		return nil
	}
	return statusError("ping", resp)
}

// GetManifest returns a manifest or image index by tag or digest reference.
func (c *Client) GetManifest(ctx context.Context, repository, reference string) (ManifestResponse, error) {
	endpoint := "/v2/" + repositoryPath(repository) + "/manifests/" + url.PathEscape(strings.TrimSpace(reference))
	resp, err := c.do(ctx, "get_manifest", http.MethodGet, endpoint, map[string]string{
		"Accept": strings.Join([]string{
			oci.MediaTypeOCIImageManifest,
			oci.MediaTypeOCIImageIndex,
			"application/vnd.oci.artifact.manifest.v1+json",
			"application/vnd.cyclonedx+json",
			"application/spdx+json",
			"application/vnd.in-toto+json",
			"application/vnd.docker.distribution.manifest.v2+json",
			"application/vnd.docker.distribution.manifest.list.v2+json",
		}, ", "),
	})
	if err != nil {
		return ManifestResponse{}, err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ManifestResponse{}, statusError("get_manifest", resp)
	}
	body, err := readBoundedBody(resp, maxManifestReadBytes, "manifest")
	if err != nil {
		return ManifestResponse{}, err
	}
	return ManifestResponse{
		Body:      body,
		Digest:    resp.Header.Get("Docker-Content-Digest"),
		MediaType: resp.Header.Get("Content-Type"),
		SizeBytes: int64(len(body)),
	}, nil
}

// GetBlob returns a content blob by digest reference.
func (c *Client) GetBlob(ctx context.Context, repository, digest string) (BlobResponse, error) {
	endpoint := "/v2/" + repositoryPath(repository) + "/blobs/" + url.PathEscape(strings.TrimSpace(digest))
	resp, err := c.do(ctx, "get_blob", http.MethodGet, endpoint, map[string]string{"Accept": "*/*"})
	if err != nil {
		return BlobResponse{}, err
	}
	defer closeBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return BlobResponse{}, statusError("get_blob", resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBlobReadBytes+1))
	if err != nil {
		return BlobResponse{}, fmt.Errorf("read OCI blob body: %w", err)
	}
	return BlobResponse{
		Body:      body,
		Digest:    strings.TrimSpace(digest),
		MediaType: resp.Header.Get("Content-Type"),
		SizeBytes: int64(len(body)),
	}, nil
}

func (c *Client) do(
	ctx context.Context,
	operation string,
	method string,
	endpoint string,
	headers map[string]string,
) (*http.Response, error) {
	requestURL := c.resolve(endpoint)
	return c.doURL(ctx, operation, method, requestURL, headers)
}

// doURL sends one request and, when the registry answers 401 with a Bearer
// WWW-Authenticate challenge for a repository endpoint, mints a token from the
// challenge realm and retries the request exactly once with it.
func (c *Client) doURL(
	ctx context.Context,
	operation string,
	method string,
	requestURL url.URL,
	headers map[string]string,
) (*http.Response, error) {
	resp, err := c.send(ctx, operation, method, requestURL, headers)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	if !c.refreshBearerToken(ctx, requestURL, resp) {
		return resp, nil
	}
	closeBody(resp.Body)
	return c.send(ctx, operation, method, requestURL, headers)
}

func (c *Client) send(
	ctx context.Context,
	operation string,
	method string,
	requestURL url.URL,
	headers map[string]string,
) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, requestURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build OCI request: %w", err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	c.applyAuth(req)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, regfail.RegistryTransportFailure("oci", "", operation, transport.HTTPError{
			Provider:  "oci",
			Message:   "request failed",
			Operation: operation,
			Cause:     err,
		})
	}
	return resp, nil
}

// applyAuth sets the credential on a request. A token minted from a
// challenge for the request's repository wins, then a configured bearer token,
// then basic credentials. It is called for the initial request and re-applied
// on same-host redirects so multi-hop registry fetches keep authenticating.
func (c *Client) applyAuth(req *http.Request) {
	if token := c.repositoryToken(repositoryKey(req.URL.Path)); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		return
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
		return
	}
	if c.username != "" || c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}
}

func (c *Client) resolve(endpoint string) url.URL {
	resolved := *c.baseURL
	basePath := strings.TrimRight(resolved.Path, "/")
	resolved.Path = path.Join(basePath, endpoint)
	if strings.HasSuffix(endpoint, "/") && !strings.HasSuffix(resolved.Path, "/") {
		resolved.Path += "/"
	}
	return resolved
}

func repositoryPath(repository string) string {
	parts := strings.Split(strings.Trim(strings.TrimSpace(repository), "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// readBoundedBody reads at most limit bytes of the response body and returns
// ErrResponseTooLarge, without buffering the rest, when the registry declared
// or sent more.
func readBoundedBody(resp *http.Response, limit int64, what string) ([]byte, error) {
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("OCI %s body declares %d bytes, limit %d: %w", what, resp.ContentLength, limit, ErrResponseTooLarge)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read OCI %s body: %w", what, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("OCI %s body exceeds %d bytes: %w", what, limit, ErrResponseTooLarge)
	}
	return body, nil
}

func closeBody(body io.Closer) {
	_ = body.Close()
}

func statusError(operation string, response *http.Response) error {
	return regfail.RegistryHTTPFailure("oci", "", operation, response.StatusCode, transport.HTTPError{
		Provider:   "oci",
		StatusCode: response.StatusCode,
		Message:    http.StatusText(response.StatusCode),
		Operation:  operation,
		RetryAfter: transport.ParseRetryAfterHeader(response.Header.Get("Retry-After")),
	})
}
