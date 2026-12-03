// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package ghcr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/httpx"
	"github.com/eshu-hq/eshu-collector-oci-registry/internal/regfail"
)

const (
	// DefaultAPIBaseURL is the default GitHub REST API endpoint used for GHCR
	// organization container-package discovery.
	DefaultAPIBaseURL = "https://api.github.com"

	defaultDiscoverLimit = 500
	discoverPageSize     = 100
	maxDiscoverPages     = 50
	maxDiscoverRedirects = 10
	maxDiscoverPageBytes = httpx.MaxResponseBytes

	githubAcceptHeader     = "application/vnd.github+json"
	githubAPIVersionHeader = "2022-11-28"
	discoverOperation      = "list_org_packages"
)

var (
	errCrossOriginRedirect = errors.New("ghcr api redirect crossed origin boundary")
	errUnsafeRedirect      = errors.New("ghcr api redirect carried unsafe URL components")
	errTooManyRedirects    = errors.New("ghcr api redirect limit exceeded")
	errCrossOriginLink     = errors.New("ghcr api pagination link crossed origin boundary")
	errUnsafeLink          = errors.New("ghcr api pagination link carried unsafe URL components")
	errInvalidLinkHeader   = errors.New("ghcr api pagination link header is malformed")
)

// DiscoverConfig configures paginated GitHub Container Registry organization
// container-package discovery.
type DiscoverConfig struct {
	Org         string
	APIBaseURL  string
	BearerToken string
	Username    string
	Password    string
	Client      *http.Client
	Limit       int
}

type githubPackage struct {
	Name string `json:"name"`
}

// DiscoverOrgPackages lists container packages belonging to a GitHub
// organization through the paginated GitHub Packages REST API
// (GET /orgs/{org}/packages?package_type=container). It returns
// deterministically sorted, deduplicated "<org>/<package>" repository names
// capped to cfg.Limit (defaulting to 500 when <= 0), along with a truncated
// flag reporting whether more packages existed past the bound.
//
// GitHub's Packages REST API can reject GitHub App installation tokens with
// HTTP 400 (classified as registry_terminal_failure) or HTTP 403 when
// packages:read / repository access is missing (classified as
// registry_auth_denied); callers hitting HTTP 400 on App tokens must use a
// classic PAT with read:packages. Every failure preserves operation
// "list_org_packages" and omits URLs, response bodies, org names, and tokens.
func DiscoverOrgPackages(ctx context.Context, cfg DiscoverConfig) ([]string, bool, error) {
	org, err := OrgName(cfg.Org)
	if err != nil {
		return nil, false, err
	}
	baseURL, err := parseAPIBaseURL(cfg.APIBaseURL)
	if err != nil {
		return nil, false, err
	}
	limit := cfg.Limit
	if limit <= 0 {
		limit = defaultDiscoverLimit
	}
	token := resolveDiscoveryToken(cfg)
	httpClient := cfg.Client
	if httpClient == nil {
		httpClient = httpx.DefaultClient(httpx.DefaultTimeout)
	}
	httpClient = clientWithSameOriginRedirectPolicy(httpClient, baseURL, token)

	requestURL := initialPackagesURL(baseURL, org)
	visited := map[string]bool{requestURL.String(): true}
	seen := make(map[string]struct{})
	truncated := false

	for page := 0; page < maxDiscoverPages; page++ {
		resp, err := doDiscoverRequest(ctx, httpClient, requestURL, token)
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			closeBody(resp.Body)
			return nil, false, discoverStatusError(resp)
		}
		names, decodeErr := decodeOrgPackagesPage(resp.Body)
		closeBody(resp.Body)
		if decodeErr != nil {
			return nil, false, decodeErr
		}
		for _, rawName := range names {
			pkgName, ok := normalizePackageName(rawName)
			if !ok {
				continue
			}
			seen[org+"/"+pkgName] = struct{}{}
		}
		if len(seen) > limit {
			truncated = true
			break
		}

		nextRef, hasNext, linkErr := nextLinkReference(resp.Header)
		if linkErr != nil {
			return nil, false, terminalDiscoverFailure(linkErr)
		}
		if !hasNext {
			break
		}
		nextURL, nextErr := validateNextLink(baseURL, requestURL, nextRef)
		if nextErr != nil {
			return nil, false, terminalDiscoverFailure(nextErr)
		}
		if len(seen) >= limit {
			truncated = true
			break
		}
		nextKey := nextURL.String()
		if visited[nextKey] {
			truncated = true
			break
		}
		if page == maxDiscoverPages-1 {
			truncated = true
			break
		}
		visited[nextKey] = true
		requestURL = nextURL
	}

	repos := make([]string, 0, len(seen))
	for repo := range seen {
		repos = append(repos, repo)
	}
	slices.Sort(repos)
	if len(repos) > limit {
		repos = repos[:limit]
	}
	return repos, truncated, nil
}

func parseAPIBaseURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = DefaultAPIBaseURL
	}
	parsed, err := httpx.ParseBaseURL("ghcr", trimmed)
	if err != nil {
		return nil, err
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("ghcr api_base_url must not include query or fragment")
	}
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return nil, fmt.Errorf("ghcr api_base_url must use https for non-loopback hosts")
	}
	return parsed, nil
}

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func resolveDiscoveryToken(cfg DiscoverConfig) string {
	if token := strings.TrimSpace(cfg.BearerToken); token != "" {
		return token
	}
	return strings.TrimSpace(cfg.Password)
}

func initialPackagesURL(baseURL *url.URL, org string) url.URL {
	requestURL := *baseURL
	basePath := strings.TrimRight(requestURL.Path, "/")
	requestURL.Path = basePath + "/orgs/" + url.PathEscape(org) + "/packages"
	requestURL.RawPath = ""
	query := url.Values{}
	query.Set("package_type", "container")
	query.Set("per_page", strconv.Itoa(discoverPageSize))
	requestURL.RawQuery = query.Encode()
	return requestURL
}

func clientWithSameOriginRedirectPolicy(client *http.Client, baseURL *url.URL, token string) *http.Client {
	copied := *client
	origCheck := client.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxDiscoverRedirects {
			return errTooManyRedirects
		}
		if !sameOrigin(baseURL, req.URL) {
			return errCrossOriginRedirect
		}
		if req.URL.User != nil {
			return errUnsafeRedirect
		}
		req.Header.Del("Authorization")
		applyDiscoveryHeaders(req, token)
		if origCheck != nil {
			return origCheck(req, via)
		}
		return nil
	}
	return &copied
}

func applyDiscoveryHeaders(req *http.Request, token string) {
	req.Header.Set("Accept", githubAcceptHeader)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersionHeader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func doDiscoverRequest(
	ctx context.Context,
	client *http.Client,
	requestURL url.URL,
	token string,
) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return nil, terminalDiscoverFailure(errors.New("build ghcr discovery request failed"))
	}
	applyDiscoveryHeaders(req, token)
	resp, err := client.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, errCrossOriginRedirect):
			return nil, terminalDiscoverFailure(errCrossOriginRedirect)
		case errors.Is(err, errUnsafeRedirect):
			return nil, terminalDiscoverFailure(errUnsafeRedirect)
		case errors.Is(err, errTooManyRedirects):
			return nil, terminalDiscoverFailure(errTooManyRedirects)
		}
		return nil, regfail.RegistryTransportFailure("ghcr", "", discoverOperation, httpx.HTTPError{
			Provider:  "ghcr",
			Message:   "request failed",
			Operation: discoverOperation,
			Cause:     err,
		})
	}
	return resp, nil
}

func discoverStatusError(response *http.Response) error {
	return regfail.RegistryHTTPFailure("ghcr", "", discoverOperation, response.StatusCode, httpx.HTTPError{
		Provider:        "ghcr",
		StatusCode:      response.StatusCode,
		Message:         http.StatusText(response.StatusCode),
		Operation:       discoverOperation,
		RetryAfter:      httpx.ParseRetryAfterHeader(response.Header.Get("Retry-After")),
		RateLimitReason: strings.TrimSpace(response.Header.Get("RateLimit-Reason")),
	})
}

func terminalDiscoverFailure(cause error) error {
	var httpErr httpx.HTTPError
	if !errors.As(cause, &httpErr) || httpErr.Operation == "" {
		cause = httpx.HTTPError{
			Provider:  "ghcr",
			Message:   "discovery failed",
			Operation: discoverOperation,
			Cause:     cause,
		}
	}
	return regfail.RegistryFailure{
		Class:   regfail.RegistryFailureTerminal,
		Message: "registry collector failed: " + regfail.RegistryFailureTerminal,
		Details: "provider=ghcr operation=" + discoverOperation,
		Cause:   cause,
	}
}

func decodeOrgPackagesPage(body io.Reader) ([]string, error) {
	limited := &io.LimitedReader{R: body, N: maxDiscoverPageBytes + 1}
	var packages []githubPackage
	decoder := json.NewDecoder(limited)
	decodeErr := decoder.Decode(&packages)
	var trailing any
	trailingErr := io.EOF
	if decodeErr == nil {
		trailingErr = decoder.Decode(&trailing)
	}
	if _, err := io.Copy(io.Discard, limited); err != nil {
		return nil, classifyDecodeError(err)
	}
	if limited.N <= 0 {
		return nil, classifyDecodeError(httpx.ErrResponseTooLarge)
	}
	if decodeErr != nil {
		return nil, classifyDecodeError(decodeErr)
	}
	if trailingErr != io.EOF {
		if trailingErr != nil {
			return nil, classifyDecodeError(trailingErr)
		}
		return nil, classifyDecodeError(errors.New("multiple JSON values"))
	}
	names := make([]string, 0, len(packages))
	for _, pkg := range packages {
		names = append(names, pkg.Name)
	}
	return names, nil
}

func classifyDecodeError(err error) error {
	httpErr := httpx.HTTPError{
		Provider:  "ghcr",
		Message:   "decode response",
		Operation: discoverOperation,
		Cause:     err,
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return regfail.RegistryTransportFailure("ghcr", "", discoverOperation, httpErr)
	}
	return terminalDiscoverFailure(httpErr)
}

func normalizePackageName(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	unescaped, err := url.PathUnescape(trimmed)
	if err != nil {
		return "", false
	}
	normalized := strings.ToLower(strings.Trim(strings.TrimSpace(unescaped), "/"))
	if normalized == "" {
		return "", false
	}
	parts := strings.Split(normalized, "/")
	for _, part := range parts {
		if !isValidPathSegment(part) {
			return "", false
		}
	}
	return normalized, true
}

func nextLinkReference(header http.Header) (string, bool, error) {
	values := header.Values("Link")
	if len(values) == 0 {
		return "", false, nil
	}
	for _, value := range values {
		links, ok := splitLinkHeader(value)
		if !ok {
			return "", false, errInvalidLinkHeader
		}
		for _, link := range links {
			closeBracket := strings.IndexByte(link, '>')
			if !strings.HasPrefix(link, "<") || closeBracket < 2 {
				return "", false, errInvalidLinkHeader
			}
			reference := strings.TrimSpace(link[1:closeBracket])
			if reference == "" {
				return "", false, errInvalidLinkHeader
			}
			suffix := strings.TrimSpace(link[closeBracket+1:])
			if suffix == "" {
				continue
			}
			mediaType, params, err := mime.ParseMediaType("application/x-link" + suffix)
			if err != nil || mediaType != "application/x-link" {
				return "", false, errInvalidLinkHeader
			}
			for _, relation := range strings.Fields(params["rel"]) {
				if strings.EqualFold(relation, "next") {
					return reference, true, nil
				}
			}
		}
	}
	return "", false, nil
}

func splitLinkHeader(value string) ([]string, bool) {
	var links []string
	start := 0
	inAngle := false
	inQuote := false
	escaped := false
	for index, character := range value {
		switch {
		case escaped:
			escaped = false
		case character == '\\' && inQuote:
			escaped = true
		case character == '"' && !inAngle:
			inQuote = !inQuote
		case character == '<' && !inQuote:
			if inAngle {
				return nil, false
			}
			inAngle = true
		case character == '>' && !inQuote:
			if !inAngle {
				return nil, false
			}
			inAngle = false
		case character == ',' && !inAngle && !inQuote:
			link := strings.TrimSpace(value[start:index])
			if link == "" {
				return nil, false
			}
			links = append(links, link)
			start = index + 1
		}
	}
	if inAngle || inQuote || escaped {
		return nil, false
	}
	last := strings.TrimSpace(value[start:])
	if last == "" {
		return nil, false
	}
	return append(links, last), true
}

func validateNextLink(baseURL *url.URL, currentURL url.URL, reference string) (url.URL, error) {
	parsed, err := url.Parse(reference)
	if err != nil {
		return url.URL{}, errInvalidLinkHeader
	}
	if parsed.User != nil {
		return url.URL{}, errUnsafeLink
	}
	next := currentURL.ResolveReference(parsed)
	if next.User != nil || next.Fragment != "" {
		return url.URL{}, errUnsafeLink
	}
	if !sameOrigin(baseURL, next) {
		return url.URL{}, errCrossOriginLink
	}
	return *next, nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func closeBody(body io.Closer) {
	if body != nil {
		_ = body.Close()
	}
}
