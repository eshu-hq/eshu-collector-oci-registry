# Troubleshoot

Start from the failure class on the work item; it's the main signal
the host passes through. The full class tables are in
[operate](operate.md).

## Troubleshooting

If everything comes back `registry_auth_denied`, check that the
`*_env` names in your config actually resolve in the worker, and for
ECR check the worker's AWS credentials, since those are minted per
claim. For private ECR repositories exceeding `tag_limit`, a
`tag_list_truncated` warning noting `ecr:DescribeImages` access denied
means the role lacks `ecr:DescribeImages` so the collector fell back to
lexicographic `/v2/<repo>/tags/list` order; grant `ecr:DescribeImages`
for recency-ordered selection. `registry_not_found` with a repository you're sure exists
usually means the `registry` and `repository` pair doesn't describe
the same repository the claim scope names. Repeated
`claim_deadline_exceeded` on a tag-heavy repository is a lease or
`tag_limit` problem, not a registry outage. And when the host only
gives you a class, run the binary locally with a recorded request so
you can read the stderr JSON line (`failure_class`, `operation`,
`http_status`, and bounded `detail`).

## GHCR org discovery (`list_org_packages` vs `fetch_token`)

Org-wide GHCR discovery (`provider: ghcr` with `org` set) calls
GitHub's Packages REST API (`GET /orgs/{org}/packages?package_type=container`,
logged as `operation: "list_org_packages"`) and then exchanges the token
at `https://ghcr.io/token` per repository (`operation: "fetch_token"`).
GitHub's Packages REST API can reject GitHub App installation tokens
(`auth_mode: host_minted`) with HTTP `400`, or deny access with HTTP
`403` when `packages: read` or repository access is missing.

| Stderr `operation` | `http_status` | `failure_class` | `detail` | What to check |
| --- | --- | --- | --- | --- |
| *(config decode)* | *(none)* | `invalid_config` | *(config reason)* | Target schema, `org` vs `repository`, or unset `bearer_token_env` |
| `resolve_host_token` | *(none)* | `registry_auth_denied` | *(none)* | Missing, empty, or scope-mismatched `host_github_app_token` on `auth_mode: host_minted` |
| `list_org_packages` | `400` | `registry_terminal_failure` | `ghcr_org_packages_rejected_check_token_type` | GitHub Packages REST API rejected the token type (commonly a GitHub App installation token under `auth_mode: host_minted`); use a classic PAT with `read:packages` via `bearer_token_env` |
| `list_org_packages` | `401` | `registry_auth_denied` | *(none)* | Expired, revoked, or malformed token |
| `list_org_packages` | `403` | `registry_auth_denied` | `ghcr_org_packages_forbidden_check_packages_read` | Token lacks `packages: read` / `read:packages` scope, org SSO authorization, or repository access |
| `list_org_packages` | `404` | `registry_not_found` | *(none)* | Organization name does not exist or is invisible to the credential |
| `list_org_packages` | `429` | `registry_rate_limited` | *(none)* | GitHub API rate limit hit; retryable |
| `list_org_packages` | `5xx` | `registry_retryable_failure` | *(none)* | Transient GitHub API error; retryable |
| `fetch_token` | `403` | `registry_auth_denied` | *(none)* | Discovery succeeded, but `ghcr.io/token` denied pull scope on a discovered package (check package visibility / repository access) |
