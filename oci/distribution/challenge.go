// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package distribution

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// bearerChallenge is the parsed Bearer WWW-Authenticate challenge of an OCI
// Distribution registry: the token realm plus the service and scope the
// registry asked the client to request.
type bearerChallenge struct {
	Realm   string
	Service string
	Scope   string
}

// parseBearerChallenge parses a WWW-Authenticate header value. It reports
// false for non-Bearer schemes, a missing realm, or malformed quoting so the
// caller keeps the original 401.
func parseBearerChallenge(header string) (bearerChallenge, bool) {
	header = strings.TrimSpace(header)
	scheme, params, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "bearer") {
		return bearerChallenge{}, false
	}
	values, ok := parseChallengeParams(params)
	if !ok {
		return bearerChallenge{}, false
	}
	challenge := bearerChallenge{
		Realm:   values["realm"],
		Service: values["service"],
		Scope:   values["scope"],
	}
	if strings.TrimSpace(challenge.Realm) == "" {
		return bearerChallenge{}, false
	}
	return challenge, true
}

// parseChallengeParams splits comma-separated key="value" auth-params,
// honoring commas and escapes inside quoted values.
func parseChallengeParams(raw string) (map[string]string, bool) {
	values := map[string]string{}
	rest := strings.TrimSpace(raw)
	for rest != "" {
		key, after, found := strings.Cut(rest, "=")
		if !found {
			return nil, false
		}
		key = strings.ToLower(strings.TrimSpace(key))
		after = strings.TrimSpace(after)
		var value string
		if strings.HasPrefix(after, `"`) {
			var builder strings.Builder
			closed := false
			index := 1
			for ; index < len(after); index++ {
				character := after[index]
				if character == '\\' && index+1 < len(after) {
					index++
					builder.WriteByte(after[index])
					continue
				}
				if character == '"' {
					closed = true
					break
				}
				builder.WriteByte(character)
			}
			if !closed {
				return nil, false
			}
			value = builder.String()
			after = strings.TrimSpace(after[index+1:])
		} else {
			value, after, _ = strings.Cut(after, ",")
			value = strings.TrimSpace(value)
			after = "," + after
		}
		values[key] = value
		after = strings.TrimSpace(after)
		after = strings.TrimPrefix(after, ",")
		rest = strings.TrimSpace(after)
	}
	return values, true
}

// repositoryKey returns the repository path of a Distribution API request
// path ("/v2/<repository>/manifests/<ref>" and the blobs, referrers, and tags
// endpoints), or "" for a path that names no repository, such as the /v2/
// ping. The operation segment is always the last marker in the path, so a
// repository whose own name contains "manifests" still resolves.
func repositoryKey(requestPath string) string {
	_, rest, found := strings.Cut(requestPath, "/v2/")
	if !found {
		return ""
	}
	rest = "/" + rest
	end := -1
	for _, marker := range []string{"/manifests/", "/blobs/", "/referrers/", "/tags/"} {
		if index := strings.LastIndex(rest, marker); index > end {
			end = index
		}
	}
	if end <= 0 {
		return ""
	}
	return rest[1:end]
}

func (c *Client) repositoryToken(repository string) string {
	if repository == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.repositoryTokens[repository]
}

// refreshBearerToken mints a repository-scoped token from the Bearer
// challenge on a registry 401 and stores it for the request's repository. It
// reports false, leaving the original 401 to surface as an auth-denied
// failure, when the 401 came from a host other than the registry (a redirect
// target's challenge is not the registry's), the challenge is not Bearer, the
// path names no repository, the realm would downgrade an HTTPS registry to a
// plain-HTTP token exchange, or the token request fails.
//
// The configured credentials go only to a realm on the registry host. A realm
// on another host is asked for a token anonymously, which still serves public
// pulls (a public registry whose token service lives on a separate host) and
// never discloses the registry's credentials to a host the registry named.
func (c *Client) refreshBearerToken(ctx context.Context, requestURL url.URL, resp *http.Response) bool {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil || !c.registryHost(resp.Request.URL.Hostname()) {
		return false
	}
	challenge, ok := parseBearerChallenge(resp.Header.Get("WWW-Authenticate"))
	if !ok {
		return false
	}
	repository := repositoryKey(requestURL.Path)
	if repository == "" || !c.realmAllowed(challenge.Realm) {
		return false
	}
	config := TokenConfig{
		Realm:   challenge.Realm,
		Service: challenge.Service,
		Scope:   challenge.Scope,
		Client:  c.client,
	}
	if realm, err := url.Parse(strings.TrimSpace(challenge.Realm)); err == nil && c.registryHost(realm.Hostname()) {
		config.Username = c.username
		config.Password = c.password
	}
	token, err := FetchBearerToken(ctx, config)
	if err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.repositoryTokens == nil {
		c.repositoryTokens = map[string]string{}
	}
	c.repositoryTokens[repository] = token
	return true
}

// registryHost reports whether host is the registry's own hostname, the same
// comparison the redirect credential policy uses.
func (c *Client) registryHost(host string) bool {
	return host != "" && strings.EqualFold(host, c.baseURL.Hostname())
}

// realmAllowed refuses a token realm that would send credentials over plain
// HTTP for an HTTPS registry. A plain-HTTP registry (local development) may
// use a plain-HTTP realm.
func (c *Client) realmAllowed(realm string) bool {
	parsed, err := url.Parse(strings.TrimSpace(realm))
	if err != nil {
		return false
	}
	switch parsed.Scheme {
	case "https":
		return true
	case "http":
		return c.baseURL.Scheme == "http"
	default:
		return false
	}
}
