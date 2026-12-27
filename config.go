// SPDX-License-Identifier: MIT
// Copyright (c) 2025-2026 eshu-hq

package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/eshu-hq/eshu-collector-oci-registry/internal/scopecursor"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/acr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/dockerhub"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ecr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/gar"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/ghcr"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/harbor"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/jfrog"
	"github.com/eshu-hq/eshu-collector-oci-registry/oci/runtime"
)

type assumeRoleJSON struct {
	Mode       string `json:"mode"`
	RoleARN    string `json:"role_arn"`
	ExternalID string `json:"external_id"`
}

// targetJSON is one repository target in the activation config. It keeps the
// in-tree wire shape (ESHU_OCI_REGISTRY_TARGETS_JSON entries) so activations
// move unchanged: secrets travel by environment reference, never inline.
type targetJSON struct {
	Provider        string          `json:"provider"`
	Registry        string          `json:"registry"`
	BaseURL         string          `json:"base_url"`
	APIBaseURL      string          `json:"api_base_url"`
	RepositoryKey   string          `json:"repository_key"`
	Repository      string          `json:"repository"`
	Org             string          `json:"org"`
	Region          string          `json:"region"`
	RegistryID      string          `json:"registry_id"`
	RegistryHost    string          `json:"registry_host"`
	ScopeID         string          `json:"scope_id"`
	AssumeRole      *assumeRoleJSON `json:"assume_role"`
	References      []string        `json:"references"`
	TagLimit        int             `json:"tag_limit"`
	RepositoryLimit int             `json:"repository_limit"`
	Visibility      string          `json:"visibility"`
	AuthMode        string          `json:"auth_mode"`
	SourceURI       string          `json:"source_uri"`
	UsernameEnv     string          `json:"username_env"`
	PasswordEnv     string          `json:"password_env"`
	BearerTokenEnv  string          `json:"bearer_token_env"`
	AWSProfile      string          `json:"aws_profile"`
	FencingToken    int64           `json:"fencing_token"`
	// AllowEmptySuccessor is the explicit operator attestation that an
	// empty or sharply shrunken successor generation is legitimate for
	// this repository. It defaults to false.
	AllowEmptySuccessor bool `json:"allow_empty_successor"`

	// Limits bounds one claim's emission for this target. It accepts the
	// snake_case keys of the activation file and the camelCase keys the
	// host forwards verbatim; every non-positive field falls back to the
	// top-level envelope value, then the handler value, then the built-in
	// default.
	Limits ResourceUse `json:"limits"`

	// TLSCACertPath points at a PEM bundle the collector trusts in addition to
	// the system pool. Use it to scan a registry served with a private or
	// self-signed CA, such as a local registry:2 over TLS, without weakening
	// trust globally.
	TLSCACertPath string `json:"tls_ca_cert_path"`
	// TLSInsecureSkipVerify disables certificate verification for this target.
	// It is test/local-only, never a production default, and is rejected when a
	// CA bundle is also supplied.
	TLSInsecureSkipVerify bool `json:"tls_insecure_skip_verify"`
}

// hostMintedTokenKey is the top-level SDK request config key carrying the
// host-minted token object the component-extension host injects per claim
// when a token provider is configured. The host owns the credential: only
// the minted token crosses the stdio boundary, as an object
// {token, scope_id}, and static activation config must not define this key.
// GHCR targets with auth_mode "host_minted" validate its scope_id and spend
// its token; all other targets accept and ignore it. Its value never reaches
// an error, a log, or a status.
const hostMintedTokenKey = "host_github_app_token" // #nosec G101 -- envelope map-key identifier, not a credential; no secret material here, and its value is never logged; triaged under #11

// resolveTarget decodes the activation config and returns the repository
// target whose scope ID matches the claim, plus that target's limits. The
// config is either one target object or {"targets":[...]} with the host
// envelope: an optional top-level limits object (snake_case or camelCase)
// and the host-minted token key. The matched target's own bounds win where
// set; the top-level envelope fills the gaps, then the handler bounds, then
// the built-in defaults. Every target requires a scope match, including a
// lone target, so a mismatched lone target is rejected at config decode
// instead of at the ScanClaim match. Secrets resolve from the process
// environment or, for GHCR host_minted targets, from host_github_app_token.
func resolveTarget(raw map[string]any, scopeID string, getenv func(string) string) (runtime.TargetConfig, ResourceUse, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	// Strict decoding below fails closed on unknown keys, so the host-owned
	// scope cursor must be gone before it. HandleWithCursor already strips and logs it;
	// this keeps direct callers tolerant too.
	raw, _ = stripHostScopeCursor(raw)
	hostToken := parseHostGitHubAppToken(raw)
	targets, topLimits, err := decodeTargets(raw)
	if err != nil {
		return runtime.TargetConfig{}, ResourceUse{}, err
	}
	if len(targets) == 0 {
		return runtime.TargetConfig{}, ResourceUse{}, fmt.Errorf("collector configuration requires at least one target")
	}

	for i, target := range targets {
		mapped, hostMinted, err := mapTargetWithAuth(target, getenv)
		if err != nil {
			return runtime.TargetConfig{}, ResourceUse{}, fmt.Errorf("targets[%d]: %w", i, err)
		}
		scope, err := scopeIDFor(mapped)
		if err != nil {
			return runtime.TargetConfig{}, ResourceUse{}, fmt.Errorf("targets[%d]: %w", i, err)
		}
		if scope == scopeID {
			resolved, err := applyMatchedTargetAuth(mapped, target, scope, hostToken, hostMinted)
			if err != nil {
				return runtime.TargetConfig{}, ResourceUse{}, err
			}
			return resolved, target.Limits.overlay(topLimits), nil
		}
	}
	return runtime.TargetConfig{}, ResourceUse{}, fmt.Errorf("no configured target matches scope_id %q", scopeID)
}

// stripHostScopeCursor removes the host-injected host_scope_cursor key from
// the top-level activation config without mutating the caller's map. It
// serves direct resolveTarget callers; Handler.HandleWithCursor extracts the
// cursor itself and uses it. A malformed or oversized value fails open to a
// normal full collection and never becomes a config error. A non-empty reason
// is the closed scopecursor token naming why a present value was unusable;
// the value itself is never echoed.
func stripHostScopeCursor(raw map[string]any) (map[string]any, string) {
	_, _, stripped, reason := scopecursor.ExtractFromConfig(raw)
	return stripped, reason
}

// decodeTargets decodes the activation config into its repository targets
// plus the top-level host envelope limits. The config is either one target
// object or {"targets":[...]} carrying the envelope the
// component-extension host forwards verbatim: an optional top-level limits
// object and the host-minted token key, both accepted and (for the token)
// ignored. Unknown keys still fail closed: the rejection never names the
// key, because an operator key can be a pasted credential.
func decodeTargets(raw map[string]any) ([]targetJSON, ResourceUse, error) {
	if raw == nil {
		return nil, ResourceUse{}, fmt.Errorf("collector configuration is required")
	}
	decode := func(cleaned map[string]any, target any) error {
		encoded, err := json.Marshal(cleaned)
		if err != nil {
			return err
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.DisallowUnknownFields()
		return decoder.Decode(target)
	}
	if _, ok := raw["targets"]; ok {
		topLimits, err := decodeTopLevelLimits(raw["limits"])
		if err != nil {
			return nil, ResourceUse{}, err
		}
		var decoded struct {
			Targets []targetJSON `json:"targets"`
		}
		if err := decode(withoutHostKeys(raw, "limits"), &decoded); err != nil {
			return nil, ResourceUse{}, fmt.Errorf("decode collector configuration targets: %s", decodeReason(err))
		}
		return decoded.Targets, topLimits, nil
	}
	var single targetJSON
	if err := decode(withoutHostKeys(raw), &single); err != nil {
		return nil, ResourceUse{}, fmt.Errorf("decode collector configuration: %s", decodeReason(err))
	}
	return []targetJSON{single}, ResourceUse{}, nil
}

// decodeTopLevelLimits parses the host envelope's top-level limits object in
// either key spelling. A missing key stays zero so the handler bounds apply;
// anything else must be the four documented budget bounds.
func decodeTopLevelLimits(value any) (ResourceUse, error) {
	if value == nil {
		return ResourceUse{}, nil
	}
	bounds, ok := value.(map[string]any)
	if !ok {
		return ResourceUse{}, fmt.Errorf("decode collector configuration limits: field limits has the wrong type")
	}
	encoded, err := json.Marshal(bounds)
	if err != nil {
		return ResourceUse{}, fmt.Errorf("decode collector configuration limits: malformed JSON")
	}
	var limits ResourceUse
	if err := json.Unmarshal(encoded, &limits); err != nil {
		return ResourceUse{}, fmt.Errorf("decode collector configuration limits: %s", decodeReason(err))
	}
	return limits, nil
}

// withoutHostKeys returns a copy of the top-level config without the named
// host envelope keys and the host-minted token key, so strict decoding stays
// fail-closed for genuinely unknown keys while tolerating the documented
// host envelope. Values are never inspected or echoed.
func withoutHostKeys(raw map[string]any, keys ...string) map[string]any {
	skip := map[string]struct{}{hostMintedTokenKey: {}}
	for _, key := range keys {
		skip[key] = struct{}{}
	}
	cleaned := make(map[string]any, len(raw))
	for key, value := range raw {
		if _, ok := skip[key]; ok {
			continue
		}
		cleaned[key] = value
	}
	return cleaned
}

// envNamePattern bounds credential references to plain environment variable
// names. The rejection names the config key and never quotes what was
// configured, so a credential pasted into one of them cannot be echoed.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envValue resolves a credential reference to its process value. A blank
// reference stays blank; anything else must be a plain environment variable
// name.
func envValue(getenv func(string) string, name, key string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	if len(name) > 128 || !envNamePattern.MatchString(name) {
		return "", fmt.Errorf("invalid environment variable name for %s", key)
	}
	return getenv(name), nil
}

func scopeIDFor(target runtime.TargetConfig) (string, error) {
	return target.ScopeID()
}

// fencingToken parses the claim fencing token. Empty stays zero; anything
// else must be an integer, because the scan stamps it on every fact boundary.
func fencingToken(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	token, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("claim fencing_token %q is not an integer", raw)
	}
	return token, nil
}

func mapTarget(target targetJSON, getenv func(string) string) (runtime.TargetConfig, error) {
	mapped, _, err := mapTargetWithAuth(target, getenv)
	return mapped, err
}

func mapTargetWithAuth(target targetJSON, getenv func(string) string) (runtime.TargetConfig, bool, error) {
	provider := oci.Provider(strings.TrimSpace(target.Provider))
	repository := strings.TrimSpace(target.Repository)
	org := strings.TrimSpace(target.Org)
	apiBaseURL := strings.TrimSpace(target.APIBaseURL)
	registry := strings.TrimSpace(firstNonBlank(target.Registry, target.RegistryHost))
	sourceURI := strings.TrimSpace(target.SourceURI)
	if org != "" && provider != oci.ProviderGHCR {
		return runtime.TargetConfig{}, false, fmt.Errorf("org is only supported for ghcr targets")
	}
	if apiBaseURL != "" && provider != oci.ProviderGHCR {
		return runtime.TargetConfig{}, false, fmt.Errorf("api_base_url is only supported for ghcr targets")
	}
	var discoverRepositories bool
	switch provider {
	case oci.ProviderDockerHub:
		name, err := dockerhub.RepositoryName(repository)
		if err != nil {
			return runtime.TargetConfig{}, false, err
		}
		repository = name
		if registry == "" {
			registry = dockerhub.RegistryHost
		}
	case oci.ProviderGHCR:
		if org != "" && repository != "" {
			return runtime.TargetConfig{}, false, fmt.Errorf("ghcr target cannot configure both org and repository")
		}
		if org != "" {
			normalizedOrg, err := ghcr.OrgName(org)
			if err != nil {
				return runtime.TargetConfig{}, false, err
			}
			org = normalizedOrg
			if registry == "" || oci.NormalizeRegistry(registry) == ghcr.RegistryHost {
				registry = ghcr.RegistryHost
			}
			discoverRepositories = true
			if sourceURI == "" {
				sourceURI = "oci://" + ghcr.RegistryHost + "/" + org
			}
		} else {
			name, err := ghcr.RepositoryName(repository)
			if err != nil {
				return runtime.TargetConfig{}, false, err
			}
			repository = name
			if registry == "" || oci.NormalizeRegistry(registry) == ghcr.RegistryHost {
				registry = ghcr.RegistryHost
			}
		}
	case oci.ProviderJFrog:
		identity, err := jfrog.RepositoryIdentity(target.BaseURL, target.RepositoryKey, repository)
		if err != nil {
			return runtime.TargetConfig{}, false, err
		}
		registry = identity.Registry
		repository = identity.Repository
	case oci.ProviderECR:
		if registry == "" {
			host, err := ecr.PrivateRegistryHost(target.RegistryID, strings.ToLower(strings.TrimSpace(target.Region)))
			if err != nil {
				return runtime.TargetConfig{}, false, err
			}
			registry = host
		}
		discoverRepositories = repository == ""
	case oci.ProviderHarbor:
		identity, err := harbor.RepositoryIdentity(target.BaseURL, repository)
		if err != nil {
			return runtime.TargetConfig{}, false, err
		}
		registry = identity.Registry
		repository = identity.Repository
	case oci.ProviderGoogleArtifactRegistry:
		host := firstNonBlank(target.RegistryHost, registry)
		identity, err := gar.RepositoryIdentity(host, repository)
		if err != nil {
			return runtime.TargetConfig{}, false, err
		}
		registry = identity.Registry
		repository = identity.Repository
	case oci.ProviderAzureContainerRegistry:
		host := firstNonBlank(target.RegistryHost, registry)
		identity, err := acr.RepositoryIdentity(host, repository)
		if err != nil {
			return runtime.TargetConfig{}, false, err
		}
		registry = identity.Registry
		repository = identity.Repository
	default:
		return runtime.TargetConfig{}, false, fmt.Errorf("unsupported provider %q", target.Provider)
	}
	// The host validator requires a source URI on every fact; fail fast on a
	// blank one instead of emitting facts the host must reject.
	if sourceURI == "" {
		return runtime.TargetConfig{}, false, fmt.Errorf("source_uri is required")
	}
	authMode, hostMinted, err := validateTargetAuth(provider, discoverRepositories, target)
	if err != nil {
		return runtime.TargetConfig{}, false, err
	}
	username, err := envValue(getenv, target.UsernameEnv, "username_env")
	if err != nil {
		return runtime.TargetConfig{}, false, err
	}
	password, err := envValue(getenv, target.PasswordEnv, "password_env")
	if err != nil {
		return runtime.TargetConfig{}, false, err
	}
	bearerToken, err := envValue(getenv, target.BearerTokenEnv, "bearer_token_env")
	if err != nil {
		return runtime.TargetConfig{}, false, err
	}
	var assumeRole *runtime.AssumeRoleConfig
	if target.AssumeRole != nil {
		assumeRole = &runtime.AssumeRoleConfig{
			Mode:       strings.TrimSpace(target.AssumeRole.Mode),
			RoleARN:    strings.TrimSpace(target.AssumeRole.RoleARN),
			ExternalID: strings.TrimSpace(target.AssumeRole.ExternalID),
		}
	}
	mapped := runtime.TargetConfig{
		Provider:             provider,
		Registry:             registry,
		BaseURL:              strings.TrimSpace(target.BaseURL),
		APIBaseURL:           apiBaseURL,
		RepositoryKey:        strings.TrimSpace(target.RepositoryKey),
		Repository:           repository,
		Org:                  org,
		Region:               strings.TrimSpace(target.Region),
		RegistryID:           strings.TrimSpace(target.RegistryID),
		RegistryHost:         registry,
		ScopeIDOverride:      strings.TrimSpace(target.ScopeID),
		AssumeRole:           assumeRole,
		References:           target.References,
		TagLimit:             target.TagLimit,
		RepositoryLimit:      target.RepositoryLimit,
		DiscoverRepositories: discoverRepositories,
		Visibility:           oci.Visibility(strings.TrimSpace(target.Visibility)),
		AuthMode:             authMode,
		SourceURI:            sourceURI,
		Username:             username,
		Password:             password,
		BearerToken:          bearerToken,
		AWSProfile:           strings.TrimSpace(target.AWSProfile),
		FencingToken:         target.FencingToken,
		// Only an explicitly attested repository bypasses the ingestion
		// store's successor-emptiness backstop.
		AllowEmptySuccessor: target.AllowEmptySuccessor,
		TLS: runtime.TLSConfig{
			CACertPath:         strings.TrimSpace(target.TLSCACertPath),
			InsecureSkipVerify: target.TLSInsecureSkipVerify,
		},
	}
	validated, err := mapped.Validate()
	return validated, hostMinted, err
}

// decodeReason keeps a JSON decode failure to its reason without echoing
// decoded values. An unknown key is reported without its name: the key comes
// from the operator or the host and can be a pasted credential, and the
// standard library's message would quote it.
func decodeReason(err error) string {
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, errLimitsUnknownField):
		return "unknown field"
	case errors.As(err, &typeErr):
		return "field " + typeErr.Field + " has the wrong type"
	case strings.HasPrefix(err.Error(), "json: unknown field"):
		return "unknown field"
	case strings.HasPrefix(err.Error(), "field "):
		// The flexible limits decoder's bounded rejections name only
		// fixed-vocabulary fields, never values.
		return err.Error()
	default:
		return "malformed JSON"
	}
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
